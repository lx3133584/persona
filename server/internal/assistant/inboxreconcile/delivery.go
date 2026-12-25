package inboxreconcile

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/textfmt"
)

type wireError interface {
	WireError() (string, json.RawMessage)
}

type errorData struct {
	Code             string `json:"code"`
	Reason           string `json:"reason"`
	ConfirmedMissing *bool  `json:"confirmed_missing"`
	Retryable        *bool  `json:"retryable"`
}

func extractWireError(err error) (code string, raw json.RawMessage, msg string, ok bool) {
	var re *rpc.Error
	if errors.As(err, &re) {
		return strings.ToLower(strings.TrimSpace(re.Code)), re.Data, re.Message, true
	}
	var we wireError
	if errors.As(err, &we) {
		c, d := we.WireError()
		return strings.ToLower(strings.TrimSpace(c)), d, err.Error(), true
	}
	return "", nil, "", false
}

func parseErrorData(raw json.RawMessage) (errorData, bool) {
	if len(raw) == 0 {
		return errorData{}, false
	}
	var d errorData
	if json.Unmarshal(raw, &d) != nil {
		return errorData{}, false
	}
	d.Code = strings.ToLower(strings.TrimSpace(d.Code))
	d.Reason = strings.ToLower(strings.TrimSpace(d.Reason))
	return d, true
}

func isTransportOrOfflineError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, apierr.ErrOffline) ||
		errors.Is(err, apierr.ErrReconnecting) ||
		errors.Is(err, rpc.ErrClosed) ||
		errors.Is(err, rpc.ErrDropped) ||
		errors.Is(err, rpc.ErrSuspended) ||
		errors.Is(err, assistantwire.ErrNoDevice) ||
		errors.Is(err, assistantwire.ErrStaleSnapshot)
}

func isExplicitNonGoneCode(code string) bool {
	switch code {
	case proto.CodeLauncherIncompatible,
		"runtime_away",
		assistantwire.CodeMachineOffline,
		assistantwire.CodeNodeClosed,
		"node_reconnecting",
		"node_restarting",
		assistantwire.CodeNoDevice,
		assistantwire.CodeStaleSnapshot,
		"handover",
		"busy",
		"conversation_busy",
		"adapter_busy",
		"compacting",
		"conversation_compacting",
		"timeout",
		"deadline_exceeded",
		"unavailable",
		"canceled":
		return true
	}
	return false
}

// SessionSendGone reports whether a DeviceSessionSend error proves the target session is permanently gone,
// deleted, or unreadable and cannot accept future sends. Transient failures, retryable refusals, missing
// transcripts without confirmed deletion, and unrelated refusals (such as launcher_incompatible, runtime_away,
// machine_offline, timeout, unavailable, canceled, or structured non-gone wire errors) return false.
func SessionSendGone(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, db.ErrConversationDeleted) {
		return true
	}
	if isTransportOrOfflineError(err) {
		return false
	}
	if code, raw, msg, ok := extractWireError(err); ok {
		if isExplicitNonGoneCode(code) {
			return false
		}
		data, hasData := parseErrorData(raw)
		if hasData {
			if (data.Retryable != nil && *data.Retryable) ||
				data.Reason == proto.NotFoundNoTranscript ||
				isExplicitNonGoneCode(data.Code) ||
				(data.ConfirmedMissing != nil && !*data.ConfirmedMissing) {
				return false
			}
			if (data.ConfirmedMissing != nil && *data.ConfirmedMissing) ||
				isSessionGoneCode(data.Code) ||
				isSessionGoneReason(data.Reason) {
				return true
			}
		}
		if isSessionGoneCode(code) {
			if code == proto.CodeNotFound && hasData && data.Reason != "" {
				return false
			}
			return true
		}
		if code == "" {
			return hasSessionGoneToken(msg)
		}
		return false
	}
	return hasSessionGoneToken(err.Error())
}

// SessionInfoConfirmedMissing reports whether a direct session.info probe authoritatively proves the target
// session is missing, deleted, or permanently unreadable. Absent data, retryable refusals, no_transcript,
// runtime_away, local-hold not_found without confirmation, and transport errors return false (fail closed).
func SessionInfoConfirmedMissing(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, db.ErrConversationDeleted) {
		return true
	}
	if isTransportOrOfflineError(err) {
		return false
	}
	code, raw, _, ok := extractWireError(err)
	if !ok || isExplicitNonGoneCode(code) {
		return false
	}
	data, hasData := parseErrorData(raw)
	if hasData && ((data.Retryable != nil && *data.Retryable) ||
		data.Reason == proto.NotFoundNoTranscript ||
		(data.ConfirmedMissing != nil && !*data.ConfirmedMissing)) {
		return false
	}
	if code == "conversation_deleted" || code == proto.NotFoundSessionUnreadable {
		return true
	}
	if code != proto.CodeNotFound || !hasData {
		return false
	}
	return (data.ConfirmedMissing != nil && *data.ConfirmedMissing) ||
		data.Reason == proto.NotFoundUnknownSession ||
		data.Reason == proto.NotFoundSessionUnreadable
}

func isSessionGoneCode(code string) bool {
	switch code {
	case proto.CodeNotFound, "conversation_deleted", "session_gone", "session_not_found", proto.NotFoundSessionUnreadable:
		return true
	}
	return false
}

func isSessionGoneReason(reason string) bool {
	switch reason {
	case proto.NotFoundSessionUnreadable, proto.NotFoundUnknownSession, "session_gone", "session_not_found", "conversation_deleted":
		return true
	}
	return false
}

func hasSessionGoneToken(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "conversation_deleted") ||
		strings.Contains(lower, "session_gone") ||
		strings.Contains(lower, "session_not_found") ||
		strings.Contains(lower, proto.NotFoundSessionUnreadable)
}

// FallbackEventTitle removes a redundant conversation-name prefix only when a real title remains.
func FallbackEventTitle(title, where string) string {
	title = strings.TrimSpace(title)
	if where == "" {
		return title
	}
	rest, ok := strings.CutPrefix(title, where+"：") // i18n-ignore: the connector's fallback title separator, matched as written
	if !ok {
		return title
	}
	if rest = strings.TrimSpace(rest); rest != "" {
		return rest
	}
	return title
}

// AgentStopDisplayTime keeps stop chain display timestamps nondecreasing across node clock skew.
func AgentStopDisplayTime(sessUpdatedAt, lastChainAt, now time.Time) time.Time {
	at := now.UTC()
	if sessUpdatedAt.After(at) {
		at = sessUpdatedAt.UTC()
	}
	if !lastChainAt.IsZero() && lastChainAt.After(at) {
		at = lastChainAt.UTC()
	}
	return at
}

// AgentStopState evaluates whether a linked child Agent session has settled and returns its failure flag and detail.
func AgentStopState(sess proto.Session, turnError string, queuedRelay int, bgRunning bool) (settled, failed bool, detail string) {
	if sess.Status == proto.StatusWorking || sess.Status == proto.StatusBlocked || sess.Starting ||
		sess.State == proto.StateNeedsYou || sess.PendingInteractions > 0 {
		return false, false, ""
	}
	failed = strings.TrimSpace(turnError) != ""
	if !failed && (queuedRelay > 0 || len(sess.Queued) > 0 || bgRunning) {
		return false, false, ""
	}
	detail = sess.LastText
	if failed {
		detail = turnError
	}
	return true, failed, textfmt.Clip(textfmt.OneLine(detail), 300)
}

// CollectMapEntries applies fn to each key/value pair in m and appends results where ok is true.
func CollectMapEntries[K comparable, V, U any](m map[K]V, fn func(K, V) (U, bool)) []U {
	out := make([]U, 0, len(m))
	for k, v := range m {
		if u, ok := fn(k, v); ok {
			out = append(out, u)
		}
	}
	return out
}

// AgentStopDuplicate inspects chain entries for a linked child session to determine whether it is linked
// and whether a stop for updatedAt was already recorded after the latest agent assignment (or predates a
// continued assignment's TurnAt floor).
func AgentStopDuplicate[T any](chain []T, match func(T) bool, agentTurnAt func(T) (*time.Time, bool), stopTurnAt func(T) (*time.Time, bool), updatedAt time.Time) (linked, duplicate bool) {
	agentAt, stoppedAt := -1, -1
	var agentFloor, stopTurn *time.Time
	for i, e := range chain {
		if !match(e) {
			continue
		}
		if floor, ok := agentTurnAt(e); ok {
			agentAt, agentFloor = i, floor
		} else if t, ok := stopTurnAt(e); ok {
			stoppedAt, stopTurn = i, t
		}
	}
	if agentAt < 0 {
		return false, false
	}
	if stoppedAt > agentAt && stopTurn != nil && !updatedAt.After(*stopTurn) {
		return true, true
	}
	if agentAt > stoppedAt && agentFloor != nil && !updatedAt.After(*agentFloor) {
		return true, true
	}
	return true, false
}

// LatestMatching returns the last element of items matching pred, if any.
func LatestMatching[T any](items []T, pred func(T) bool) (T, bool) {
	for i := len(items) - 1; i >= 0; i-- {
		if pred(items[i]) {
			return items[i], true
		}
	}
	var zero T
	return zero, false
}

// MapKeySet collects unique keys produced by keyOf across a map's values.
func MapKeySet[K comparable, V any](m map[K]V, keyOf func(V) string) map[string]bool {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]bool, len(m))
	for _, v := range m {
		if k := keyOf(v); k != "" {
			out[k] = true
		}
	}
	return out
}

// EnrichedPayload combines the event body with any attached reply/thread previews,
// recent DM context, and extracted URLs so the entire external text is accounted for under the
// 3 KiB eventExternalBytes budget and retained verbatim in expand_event if spilled.
// When none of the extra context fields are set, it returns the first that is set of Payload and Summary unchanged.
func EnrichedPayload(work assistantwire.ExternalInboxEvent) string {
	base := textfmt.FirstNonEmpty(work.Payload, work.Summary)
	if work.ReplyPreview == "" && work.ThreadRootPreview == "" && len(work.RecentContext) == 0 && len(work.URLs) == 0 {
		return base
	}
	var b strings.Builder
	if base != "" {
		b.WriteString(base)
	}
	appendLine := func(prefix, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(prefix)
		b.WriteString(value)
	}
	appendLine("Quoted reply: ", work.ReplyPreview)
	appendLine("Thread root: ", work.ThreadRootPreview)
	for _, line := range work.RecentContext {
		appendLine("Recent message: ", line)
	}
	for _, u := range work.URLs {
		appendLine("URL: ", u)
	}
	return b.String()
}

// WithoutContext is work without what EnrichedPayload adds to its body.
func WithoutContext(work assistantwire.ExternalInboxEvent) assistantwire.ExternalInboxEvent {
	work.ReplyPreview = ""
	work.ThreadRootPreview = ""
	work.RecentContext = nil
	work.URLs = nil
	return work
}
