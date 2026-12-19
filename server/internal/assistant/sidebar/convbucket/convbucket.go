// Package convbucket classifies assistant conversations into the standard list or a hidden
// automated bucket (scheduled tasks and inbox handling) using manager-authoritative rules.
//
//persona:layer library
package convbucket

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// Hub fixed title kinds emitted when opening scheduled-task and inbox-handling conversations
// (docs/protocol/protocol.md "Origin of assistant chats").
const (
	titleKindScheduled = "定时"
	titleKindInbox     = "收件箱"
)

// Input carries the manager-side facts used to assign a conversation's ListBucket.
// Zero values represent an ordinary unpinned user conversation without legacy evidence.
type Input struct {
	Origin             string
	Title              string
	IsMain             bool
	IsLeader           bool
	IsPinned           bool
	IsBackground       bool
	LegacyTaskSession  bool // matched schedule RunSessionID / run history, excluding task.SessionID targets
	LegacyInboxSession bool // matched an inbox item's AI handling session
}

// LegacyEvidence supplies optional pure in-memory session-ID matches for legacy rows whose origin is empty.
type LegacyEvidence struct {
	Inbox map[string]bool
	Tasks map[string]bool
}

// LegacyEvidenceFrom converts raw inbox and schedule task evidence maps into boolean session-ID sets.
func LegacyEvidenceFrom[I any](inbox map[string]I, tasks map[string]string) LegacyEvidence {
	out := LegacyEvidence{Inbox: make(map[string]bool, len(inbox)), Tasks: make(map[string]bool, len(tasks))}
	for id := range inbox {
		out.Inbox[id] = true
	}
	for id := range tasks {
		out.Tasks[id] = true
	}
	return out
}

// Classify returns the authoritative ListBucket for one assistant conversation.
//
// Precedence:
//  1. Main, direction leader, or user-pinned conversations stay in the standard list.
//     When they would otherwise be classified as automated, ListBucketStandard is returned
//     explicitly so clients do not re-classify them from origin.
//  2. The built-in background supervisor or origin == "task" maps to ListBucketScheduled.
//  3. origin == "inbox" maps to ListBucketInbox.
//  4. Legacy conversations with empty origin use pure in-memory fallback evidence
//     (inbox agent link, task own-session link excluding task.SessionID targets, or fixed
//     "MMDD | 定时 | ..." / "MMDD | 收件箱 | ..." titles), deliberately ignoring titles.By == "task"
//     so historical meeting titles are never misclassified.
//  5. All remaining conversations return ListBucketUnset (omitted on the wire, standard).
func Classify(in Input) proto.ListBucket {
	raw := rawAutomated(in)
	if in.IsMain || in.IsLeader || in.IsPinned {
		if raw.IsAutomated() {
			return proto.ListBucketStandard
		}
		return proto.ListBucketUnset
	}
	return raw
}

func rawAutomated(in Input) proto.ListBucket {
	if in.IsBackground || in.Origin == "task" {
		return proto.ListBucketScheduled
	}
	if in.Origin == "inbox" {
		return proto.ListBucketInbox
	}
	if in.Origin != "" {
		return proto.ListBucketUnset
	}
	if in.LegacyInboxSession {
		return proto.ListBucketInbox
	}
	if in.LegacyTaskSession {
		return proto.ListBucketScheduled
	}
	switch TitleKind(in.Title) {
	case titleKindInbox:
		return proto.ListBucketInbox
	case titleKindScheduled:
		return proto.ListBucketScheduled
	default:
		return proto.ListBucketUnset
	}
}

// AssignViews stamps ListBucket on every SessionView in views using manager settings and lazy legacy evidence.
// When bgID is non-empty, it ensures a view exists for the background supervisor so it always carries
// ListBucketScheduled even before an origin record is saved. loadLegacy is called at most once and only when
// an unpromoted view has an empty origin.
func AssignViews(
	views map[string]*assistantwire.SessionView,
	view func(id, machine string) *assistantwire.SessionView,
	mainID string,
	leaders []string,
	pins []assistantwire.ConversationPin,
	bgID, bgMachine string,
	loadLegacy func() LegacyEvidence,
) {
	if bgID != "" && bgID != mainID {
		view(bgID, bgMachine)
	}
	leaderSet := make(map[string]bool, len(leaders))
	for _, id := range leaders {
		if id != "" && id != mainID {
			leaderSet[id] = true
		}
	}
	pinSet := make(map[string]bool, len(pins))
	for _, p := range pins {
		if id := string(p.ConversationID); id != "" && id != mainID && id != bgID {
			pinSet[id] = true
		}
	}
	var (
		legacyLoaded bool
		legacy       LegacyEvidence
	)
	for id, v := range views {
		isMain := id == mainID && mainID != ""
		isLeader := leaderSet[id]
		isPinned := pinSet[id]
		isBg := id == bgID && bgID != ""
		if v.Origin == "" && !isBg && !legacyLoaded && loadLegacy != nil {
			legacy = loadLegacy()
			legacyLoaded = true
		}
		v.ListBucket = Classify(Input{
			Origin:             v.Origin,
			Title:              v.Title,
			IsMain:             isMain,
			IsLeader:           isLeader,
			IsPinned:           isPinned,
			IsBackground:       isBg,
			LegacyTaskSession:  legacy.Tasks[id],
			LegacyInboxSession: legacy.Inbox[id],
		})
	}
}

// DecorateRow applies the manager-classified ListBucket onto a decorated assistant Session row.
// When hasView is true, the SessionView's bucket is authoritative (preserving pin/leader/main promotions);
// otherwise it classifies from the row's own origin, title, main, and background-supervisor match.
func DecorateRow(row *proto.Session, view assistantwire.SessionView, hasView, isMain, isBackground bool) {
	if hasView {
		bucket := view.ListBucket
		if bucket == proto.ListBucketUnset && isBackground && !isMain {
			bucket = proto.ListBucketScheduled
		}
		row.SetListBucket(bucket)
		return
	}
	row.SetListBucket(Classify(Input{
		Origin:       row.Origin,
		Title:        row.Title,
		IsMain:       isMain,
		IsBackground: isBackground,
	}))
}

// EffectiveBucket returns c's effective bucket: an explicit manager-assigned ListBucket wins
// (including ListBucketStandard for pinned/leader/main automated chats), falling back to
// origin and legacy title classification only when ListBucket is unset.
func EffectiveBucket(c proto.Session) proto.ListBucket {
	if b := c.ListBucket(); b != proto.ListBucketUnset {
		return b
	}
	return Classify(Input{Origin: c.Origin, Title: c.Title})
}

// IsHiddenSession reports whether c belongs in a hidden automated bucket (scheduled or inbox).
func IsHiddenSession(c proto.Session) bool {
	return EffectiveBucket(c).IsAutomated()
}

// SearchResultBucket returns the bucket to expose on a chat search result row, ensuring the main chat
// never appears automated even when served from offline history.
func SearchResultBucket(c proto.Session, main string) proto.ListBucket {
	if c.SessionID == main && main != "" {
		if rawAutomated(Input{Origin: c.Origin, Title: c.Title}).IsAutomated() {
			return proto.ListBucketStandard
		}
		return proto.ListBucketUnset
	}
	return EffectiveBucket(c)
}

// ParseIncludeAutomated parses the optional include_automated query parameter ("1" or "true" enables).
func ParseIncludeAutomated(raw string) bool {
	v := strings.TrimSpace(raw)
	return v == "1" || strings.EqualFold(v, "true")
}

// FilterSearchCandidates removes hidden automated conversations unless includeAutomated is true.
// The main conversation is never filtered out.
func FilterSearchCandidates(rows []proto.Session, main string, includeAutomated bool) []proto.Session {
	if includeAutomated {
		return rows
	}
	return slices.DeleteFunc(slices.Clone(rows), func(c proto.Session) bool {
		return SearchResultBucket(c, main).IsAutomated()
	})
}

// ShowInToolList reports whether c should appear in conversations_list tool output.
// The caller's own conversation is always kept visible; other hidden automated conversations require includeAutomated.
func ShowInToolList(c proto.Session, self string, includeAutomated bool) bool {
	if includeAutomated || (self != "" && c.SessionID == self) {
		return true
	}
	return !IsHiddenSession(c)
}

// FormatToolList renders the summary header or empty-state text for conversations_list output.
func FormatToolList(n, limit int, query, tag string, includeArchived bool, body string) string {
	if n == 0 {
		var filters []string
		if strings.TrimSpace(query) != "" {
			filters = append(filters, fmt.Sprintf("query %q", query))
		}
		if tag != "" {
			filters = append(filters, fmt.Sprintf("tag %q", tag))
		}
		if len(filters) > 0 {
			return "No conversation matches " + strings.Join(filters, " and ") + "."
		}
		return "No conversations."
	}
	head := fmt.Sprintf("%d conversation(s), newest activity first", n)
	if !includeArchived {
		head += " (archived ones left out)"
	}
	if tag != "" {
		head += fmt.Sprintf(" (tag %q)", tag)
	}
	if n > limit {
		head += fmt.Sprintf("; the first %d", limit)
	}
	return head + ":\n" + body
}

// TitleKind extracts the middle <kind> token from a fixed "MMDD | <kind> | <topic>" hub title,
// returning "" when title does not follow that format.
func TitleKind(title string) string {
	s := strings.TrimSpace(title)
	if len(s) < 6 {
		return ""
	}
	for i := range 4 {
		if s[i] < '0' || s[i] > '9' {
			return ""
		}
	}
	rest := strings.TrimSpace(s[4:])
	if !strings.HasPrefix(rest, "|") {
		return ""
	}
	rest = rest[1:]
	kind, after, ok := strings.Cut(rest, "|")
	if !ok || strings.TrimSpace(after) == "" {
		return ""
	}
	return strings.TrimSpace(kind)
}
