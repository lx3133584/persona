package taskapp

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

const externalDigestDefault = time.Hour

// CodeDeliveryRef identifies an exact review or issue on a code delivery provider.
func CodeDeliveryRef(ref w.ExternalRef) bool {
	switch ref.Provider {
	case "github", "gitlab":
		return ref.Item.Kind == w.ExternalKindPull || ref.Item.Kind == w.ExternalKindIssue || ref.Provider == "gitlab" && ref.Item.Kind == "merge_request"
	default:
		return false
	}
}

// CodeActionSignal accepts structured PR checks or reviews, never guesses from the update text.
func CodeActionSignal(ref w.ExternalRef, kind string, event w.ExternalEventID) bool {
	if !CodeDeliveryRef(ref) || ref.Item.Kind == w.ExternalKindIssue {
		return false
	}
	switch kind {
	case "ci_failed", "merge_conflict", "review_requested":
		return true
	default:
		id, ok := strings.CutPrefix(string(event), "review:")
		n, err := strconv.ParseUint(id, 10, 64)
		return ok && err == nil && n > 0
	}
}

// HumanConversationRef identifies the communication sources that need a routing verdict even for one candidate.
func HumanConversationRef(ref w.ExternalRef, kind string) bool {
	if ref.Provider == "mail" || ref.Provider == "lark" || ref.Container.Kind == "chat" {
		return true
	}
	switch kind {
	case "dm", "group", "mention":
		return true
	default:
		return false
	}
}

// InboxTaskBinding returns the closest policy override for a manually selected task.
func InboxTaskBinding(path []w.ExternalRef, bindings []w.ExternalBinding, task w.TaskID) *w.ExternalBinding {
	for _, ref := range path {
		for i := range bindings {
			b := &bindings[i]
			if b.ExternalRef == ref && b.TargetKind == w.ExternalTargetTodo && b.TargetID == w.ExternalTargetID(task) {
				return b
			}
		}
	}
	return nil
}

// DirectExternalAgent applies the delivery preference inside the code-entity boundary.
func DirectExternalAgent(ref w.ExternalRef, route w.ExternalDeliveryRoute, parked bool) bool {
	if parked {
		return false
	}
	switch route {
	case "", w.ExternalDeliveryAuto, w.ExternalDeliveryAgentIfLive:
		return CodeDeliveryRef(ref)
	default:
		return false
	}
}

// LiveExternalAgent admits only a listed session that can accept a normal send.
func LiveExternalAgent(session proto.Session) bool {
	if session.SessionID == "" || session.ReadOnlyReason != "" || session.Starting {
		return false
	}
	switch session.Status {
	case proto.StatusIdle, proto.StatusWorking, proto.StatusBlocked, proto.StatusDone:
		return true
	default:
		return false
	}
}

// ResumeExternalPlan recognizes a gate decision or an attempt that must be reconciled.
func ResumeExternalPlan(plan *w.ExternalInboxPlan) bool {
	return plan != nil && (plan.Admitted || plan.Owner != nil && (plan.Owner.Tried || plan.Owner.Delivered))
}

// PassiveExternalPlan keeps the planned destinations but moves unattempted work into the feed.
func PassiveExternalPlan(plan w.ExternalInboxPlan) w.ExternalInboxPlan {
	plan.Ask = false
	if owner := plan.Owner; owner != nil && !owner.Tried && !owner.Delivered {
		if !owner.AutoTodo {
			plan.FYI = append(slices.Clone(plan.FYI), w.ExternalInboxDelivery{
				Target: owner.Target, Scope: owner.Scope, RuleID: owner.RuleID,
				SilentRoute: owner.SilentRoute, IsolateUnattributed: owner.IsolateUnattributed,
				TargetMachine: owner.TargetMachine, TargetSession: owner.TargetSession,
			})
		}
		plan.Owner = nil
	}
	return plan
}

// FilterUsesV3Predicates reports whether filter uses Phase-2 v3 RE2 regex predicates
// (content_regexes or url_regexes in positive or exclude filters).
func FilterUsesV3Predicates(filter *w.ExternalPreFilter) bool {
	if filter == nil {
		return false
	}
	if len(filter.ContentRegexes) > 0 || len(filter.URLRegexes) > 0 {
		return true
	}
	return filter.Exclude != nil && (len(filter.Exclude.ContentRegexes) > 0 || len(filter.Exclude.URLRegexes) > 0)
}

// FilterUsesV2OrV3Predicates reports whether filter uses Phase-1 v2 or Phase-2 v3 predicates
// (chat_kinds, at_me, exclude, content_regexes, or url_regexes). Classic v1 filters use only
// kinds, senders, keywords, and mentions.
func FilterUsesV2OrV3Predicates(filter *w.ExternalPreFilter) bool {
	if filter == nil {
		return false
	}
	return len(filter.ChatKinds) > 0 || filter.AtMe != nil ||
		FilterUsesV3Predicates(filter) || filter.Exclude != nil
}

// WatchUsesV2OrV3Predicates reports whether filter uses Phase-1 v2 or Phase-2 v3 predicates.
func WatchUsesV2OrV3Predicates(filter *w.ExternalPreFilter) bool {
	return FilterUsesV2OrV3Predicates(filter)
}

// EvaluateExternalPolicyFilter evaluates a binding or scoped policy's PreFilter against ev.
// Policies using v2/v3 predicates (including positive or exclude RE2 regexes on non-hard-rule
// bindings and scoped policies) fail closed on Meta-less multi-event batches when per-event
// evidence is unattributed, while classic v1-only policies preserve exact baseline behavior.
func EvaluateExternalPolicyFilter(filter *w.ExternalPreFilter, ev w.ExternalInboxEvent) (bool, w.ExternalFilterReason) {
	if FilterUsesV2OrV3Predicates(filter) {
		return EvaluateExternalHardRuleFilter(filter, ev)
	}
	return EvaluateExternalFilter(filter, ev)
}

// EvaluateExternalWatchFilter evaluates a watch rule's PreFilter against ev.
// Watches that use v2/v3 predicates strictly require attributable evidence on Meta-less
// multi-event batches (failing closed when evidence is missing), while classic v1 watches
// preserve existing behavior.
func EvaluateExternalWatchFilter(filter *w.ExternalPreFilter, ev w.ExternalInboxEvent) (bool, w.ExternalFilterReason) {
	return EvaluateExternalPolicyFilter(filter, ev)
}

// SelectExternalWatches deterministically matches active watch rules along the event path
// using ExternalPreFilter without invoking any model.
func SelectExternalWatches(ev w.ExternalInboxEvent, watches []w.ExternalWatch) []w.ExternalWatch {
	if len(watches) == 0 || len(ev.Path) == 0 {
		return nil
	}
	var matched []w.ExternalWatch
	seen := map[w.ExternalWatchID]bool{}
	for _, rule := range watches {
		if rule.Status != w.ExternalWatchActive || seen[rule.ID] {
			continue
		}
		if !slices.Contains(ev.Path, rule.ExternalRef) {
			continue
		}
		if ok, _ := EvaluateExternalWatchFilter(&rule.PreFilter, ev); !ok {
			continue
		}
		seen[rule.ID] = true
		matched = append(matched, rule)
	}
	return matched
}

func ExternalPolicyTime(at time.Time, policy w.ExternalPolicy) (time.Time, bool) {
	switch *policy.Mode {
	case "realtime":
		return at, true
	case "digest":
		interval := externalDigestDefault
		if policy.DigestIntervalMinutes != nil {
			interval = time.Duration(*policy.DigestIntervalMinutes) * time.Minute
		}
		return at.Truncate(interval).Add(interval), true
	default:
		return time.Time{}, false
	}
}

func ExternalEventMentions(ownerMentioned, everyoneMentioned bool, kind string) []string {
	var mentions []string
	if ownerMentioned {
		mentions = append(mentions, w.ExternalMentionMe)
	}
	if everyoneMentioned {
		mentions = append(mentions, w.ExternalMentionAll)
	}
	if w.InboxItemKind(kind) == w.InboxItemKindDM {
		mentions = append(mentions, w.ExternalMentionDirect)
	}
	return mentions
}

const maxCompiledRegexCache = 512

var compiledRegexCache = struct {
	mu sync.RWMutex
	m  map[string]*regexp.Regexp
}{
	m: make(map[string]*regexp.Regexp),
}

func compileCachedRegex(pattern string) (*regexp.Regexp, bool) {
	compiledRegexCache.mu.RLock()
	re, ok := compiledRegexCache.m[pattern]
	compiledRegexCache.mu.RUnlock()
	if ok {
		return re, re != nil
	}
	re, err := regexp.Compile(pattern)
	compiledRegexCache.mu.Lock()
	if len(compiledRegexCache.m) >= maxCompiledRegexCache {
		compiledRegexCache.m = make(map[string]*regexp.Regexp)
	}
	if err != nil {
		compiledRegexCache.m[pattern] = nil
		compiledRegexCache.mu.Unlock()
		return nil, false
	}
	compiledRegexCache.m[pattern] = re
	compiledRegexCache.mu.Unlock()
	return re, true
}

// ExternalHardRuleFilterMatches evaluates a Layer-1 hard-rule pre-filter against ev.
// On Meta-less multi-event batches (UnattributedMetadata), sender/mention/at_me predicates fail
// closed, and keyword/regex predicates match strictly against ev.AttributedBody (or
// fail closed when UnattributedBody is true), preventing cross-event leakage without altering
// baseline classic ExternalFilterMatches behavior for existing watches and scoped bindings.
func ExternalHardRuleFilterMatches(filter *w.ExternalPreFilter, ev w.ExternalInboxEvent) bool {
	matched, _ := EvaluateExternalHardRuleFilter(filter, ev)
	return matched
}

// EvaluateExternalHardRuleFilter evaluates a Layer-1 hard-rule (or v2/v3 watch) pre-filter
// and returns the match decision together with the exact filter reason.
// On Meta-less multi-event batches (UnattributedMetadata), sender, mention, at_me, and URL
// predicates fail closed because batch-level metadata and links cannot be attributed to one
// composed event; keyword and content-regex predicates match strictly against ev.AttributedBody
// (or fail closed when UnattributedBody is true).
func EvaluateExternalHardRuleFilter(filter *w.ExternalPreFilter, ev w.ExternalInboxEvent) (bool, w.ExternalFilterReason) {
	if filter == nil {
		return true, w.ExternalFilterReasonMatched
	}
	if ev.UnattributedMetadata {
		if len(filter.Senders) > 0 || filter.AtMe != nil || len(filter.Mentions) > 0 || len(filter.URLRegexes) > 0 ||
			(filter.Exclude != nil && (len(filter.Exclude.Senders) > 0 || filter.Exclude.AtMe != nil || len(filter.Exclude.URLRegexes) > 0 || len(filter.Exclude.ContentRegexes) > 0)) {
			return false, w.ExternalFilterReasonUnattributedMetadata
		}
		if ev.UnattributedBody {
			if len(filter.Keywords) > 0 || len(filter.ContentRegexes) > 0 ||
				(filter.Exclude != nil && (len(filter.Exclude.Keywords) > 0 || len(filter.Exclude.ContentRegexes) > 0)) {
				return false, w.ExternalFilterReasonUnattributedBody
			}
		}
		scoped := ev
		scoped.Senders = nil
		scoped.Mentions = nil
		scoped.AtMe = false
		scoped.ReplyPreview = ""
		scoped.ThreadRootPreview = ""
		scoped.RecentContext = nil
		scoped.URL = ""
		scoped.URLs = nil
		if ev.UnattributedBody {
			scoped.Body = ""
			scoped.Summary = ""
		} else {
			scoped.Body = ev.AttributedBody
			scoped.Summary = ev.AttributedBody
		}
		return EvaluateExternalFilter(filter, scoped)
	}
	return EvaluateExternalFilter(filter, ev)
}

func ExternalFilterMatches(filter *w.ExternalPreFilter, ev w.ExternalInboxEvent) bool {
	matched, _ := EvaluateExternalFilter(filter, ev)
	return matched
}

// EvaluateExternalFilter evaluates filter against ev and returns both the boolean decision and reason.
func EvaluateExternalFilter(filter *w.ExternalPreFilter, ev w.ExternalInboxEvent) (bool, w.ExternalFilterReason) {
	if filter == nil {
		return true, w.ExternalFilterReasonMatched
	}
	// Keywords and @ mentions are looked for in the title and the newest message: its full text when the source sent
	// it (Body), else its short preview (Summary), as before. Payload is never searched: it also holds the
	// conversation's earlier messages, so a word said once would match every later update in that conversation.
	newest := ev.Summary
	if strings.TrimSpace(ev.Body) != "" {
		newest = ev.Body
	}
	text := strings.ToLower(ev.Title + "\n" + newest)
	contentCorpus := externalContentCorpus(ev, newest)
	eventURLs := externalEventURLs(ev)
	atMe := ev.AtMe || slices.Contains(ev.Mentions, w.ExternalMentionMe)
	if len(filter.ChatKinds) > 0 && !externalChatKindMatches(filter.ChatKinds, ev.ChatKind) {
		return false, w.ExternalFilterReasonChatKindMismatch
	}
	if filter.AtMe != nil && atMe != bool(*filter.AtMe) {
		return false, w.ExternalFilterReasonAtMeMismatch
	}
	if len(filter.Keywords) > 0 && !slices.ContainsFunc(filter.Keywords, func(keyword string) bool {
		return strings.Contains(text, strings.ToLower(keyword))
	}) {
		return false, w.ExternalFilterReasonKeywordMismatch
	}
	if len(filter.ContentRegexes) > 0 && !anyRegexMatchesAny(filter.ContentRegexes, contentCorpus, false) {
		return false, w.ExternalFilterReasonContentRegexMismatch
	}
	if len(filter.URLRegexes) > 0 && !anyRegexMatchesAny(filter.URLRegexes, eventURLs, false) {
		return false, w.ExternalFilterReasonURLRegexMismatch
	}
	if len(filter.Senders) > 0 && !slices.ContainsFunc(filter.Senders, func(term string) bool {
		return slices.ContainsFunc(ev.Senders, func(sender string) bool { return strings.EqualFold(sender, term) })
	}) {
		return false, w.ExternalFilterReasonSenderMismatch
	}
	if len(filter.Kinds) > 0 && !slices.ContainsFunc(filter.Kinds, func(kind string) bool {
		return strings.EqualFold(string(ev.Kind), kind)
	}) {
		return false, w.ExternalFilterReasonKindMismatch
	}
	if len(filter.Mentions) > 0 {
		mentions := strings.FieldsFunc(text, func(r rune) bool {
			return r != '@' && r != '_' && r != '-' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if !slices.ContainsFunc(filter.Mentions, func(term string) bool {
			term = strings.TrimPrefix(strings.ToLower(term), "@")
			if term == w.ExternalMentionDirect {
				return slices.Contains(ev.Mentions, term)
			}
			return slices.Contains(mentions, "@"+term) || slices.Contains(ev.Mentions, term)
		}) {
			return false, w.ExternalFilterReasonMentionMismatch
		}
	}
	if ex := filter.Exclude; ex != nil {
		if reason, excluded := externalExcludeReason(ex, ev, text, contentCorpus, eventURLs, atMe); excluded {
			return false, reason
		}
	}
	return true, w.ExternalFilterReasonMatched
}

func externalContentCorpus(ev w.ExternalInboxEvent, newest string) []string {
	parts := make([]string, 0, 4+len(ev.RecentContext))
	if s := strings.TrimSpace(ev.Title); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(newest); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(ev.ReplyPreview); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(ev.ThreadRootPreview); s != "" {
		parts = append(parts, s)
	}
	for _, line := range ev.RecentContext {
		if s := strings.TrimSpace(line); s != "" {
			parts = append(parts, s)
		}
	}
	return parts
}

func externalEventURLs(ev w.ExternalInboxEvent) []string {
	if ev.URL == "" && len(ev.URLs) == 0 {
		return nil
	}
	out := make([]string, 0, 1+len(ev.URLs))
	if s := strings.TrimSpace(ev.URL); s != "" {
		out = append(out, s)
	}
	for _, u := range ev.URLs {
		s := strings.TrimSpace(u)
		if s == "" || slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func anyRegexMatchesAny(patterns, corpus []string, invalidMatches bool) bool {
	for _, pat := range patterns {
		re, ok := compileCachedRegex(pat)
		if !ok {
			if invalidMatches {
				return true
			}
			continue
		}
		for _, text := range corpus {
			if re.MatchString(text) {
				return true
			}
		}
	}
	return false
}

func externalChatKindMatches(allowed []w.ExternalChatKind, actual w.ExternalChatKind) bool {
	if actual == "" {
		return false
	}
	norm := w.ExternalChatKind(strings.ToLower(strings.TrimSpace(string(actual))))
	if norm == "dm" {
		norm = w.ExternalChatDirect
	}
	return slices.ContainsFunc(allowed, func(kind w.ExternalChatKind) bool {
		k := w.ExternalChatKind(strings.ToLower(strings.TrimSpace(string(kind))))
		if k == "dm" {
			k = w.ExternalChatDirect
		}
		return k == norm
	})
}

func externalExcludeReason(ex *w.ExternalPreFilterExclude, ev w.ExternalInboxEvent, lowerText string, contentCorpus, eventURLs []string, atMe bool) (w.ExternalFilterReason, bool) {
	if len(ex.ChatKinds) > 0 && externalChatKindMatches(ex.ChatKinds, ev.ChatKind) {
		return w.ExternalFilterReasonExcludedChatKind, true
	}
	if ex.AtMe != nil && atMe == bool(*ex.AtMe) {
		return w.ExternalFilterReasonExcludedAtMe, true
	}
	if len(ex.Senders) > 0 && slices.ContainsFunc(ex.Senders, func(term string) bool {
		return slices.ContainsFunc(ev.Senders, func(sender string) bool { return strings.EqualFold(sender, term) })
	}) {
		return w.ExternalFilterReasonExcludedSender, true
	}
	if len(ex.Keywords) > 0 && slices.ContainsFunc(ex.Keywords, func(keyword string) bool {
		return strings.Contains(lowerText, strings.ToLower(keyword))
	}) {
		return w.ExternalFilterReasonExcludedKeyword, true
	}
	if len(ex.ContentRegexes) > 0 && anyRegexMatchesAny(ex.ContentRegexes, contentCorpus, true) {
		return w.ExternalFilterReasonExcludedContentRegex, true
	}
	if len(ex.URLRegexes) > 0 && anyRegexMatchesAny(ex.URLRegexes, eventURLs, true) {
		return w.ExternalFilterReasonExcludedURLRegex, true
	}
	return "", false
}
