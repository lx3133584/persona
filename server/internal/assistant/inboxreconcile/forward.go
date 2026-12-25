package inboxreconcile

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// ExternalPathKey is path as one string, for comparing.
func ExternalPathKey(path []assistantwire.ExternalRef) string {
	refs := make([]string, len(path))
	for i, r := range path {
		refs[i] = strings.Join([]string{string(r.Provider), string(r.Channel), string(r.Container.Kind), string(r.Container.ID), string(r.Item.Kind), string(r.Item.ID)}, "\x1f")
	}
	return strings.Join(refs, "\x00")
}

// RouteDelivered is route once the delivery op went in, with the last keep of those that did. own: it is the route's.
func RouteDelivered(route *assistantwire.InboxExternalRoute, op string, own bool, keep int) *assistantwire.InboxExternalRoute {
	next := *route
	ops := append(slices.Clone(next.DeliveredOps), op)
	next.DeliveredOps = ops[max(len(ops)-keep, 0):]
	if own {
		next.DeliveredOp = op
	}
	return &next
}

// KeepNewest leaves the keep newest entries of m, whose times are at.
func KeepNewest[V any](m map[string]V, keep int, at func(V) time.Time) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return at(m[b]).Compare(at(m[a])) })
	for _, k := range keys[min(keep, len(keys)):] {
		delete(m, k)
	}
}

// ForwardFallbackNotice tells a supervisor of an Inbox event that could not go to the task's Agent.
func ForwardFallbackNotice(todoID, title, canonicalURL, reason, envelope string) string {
	return fmt.Sprintf("Inbox auto-forward fallback for task %q (%s)\n", textfmt.Clip(textfmt.OneLine(title), 120), todoID) +
		"Canonical URL: " + canonicalURL + "\nFallback reason: " + reason + "\n" +
		"Could not deliver this event directly to the bound Agent; please review and decide the next step.\n\n" + envelope
}

// ForwardAudit is the feed row of the task an Inbox item was forwarded to.
func ForwardAudit(from, itemID, sender, canonicalURL, status, machineID, sessionID, reason string) map[string]string {
	summary := fmt.Sprintf("Inbox auto-forward (%s): %s from %s (%s)", status, canonicalURL, textfmt.OneLine(sender), itemID)
	if reason != "" {
		summary += " — " + reason
	}
	body := map[string]string{"text": summary, "from": from, "inbox_item": itemID, "canonical_url": canonicalURL, "todo_forward_status": status}
	for k, v := range map[string]string{"machine_id": machineID, "session_id": sessionID, "reason": reason} {
		if v != "" {
			body[k] = v
		}
	}
	return body
}

// IsolateLayer1ExternalWork strips cross-event batch text and unattributed batch
// sender/mention/context fields when delivering or projecting a Layer-1 hard-rule event
// OR a non-hard-rule v2/v3 predicate route composed from a Meta-less multi-event batch.
// Classic v1-only watches and bindings continue using the original work snapshot unchanged.
func IsolateLayer1ExternalWork(work assistantwire.ExternalInboxWork, isolate bool) assistantwire.ExternalInboxWork {
	if !isolate || !work.UnattributedMetadata {
		return work
	}
	work.Senders = nil
	work.Mentions = nil
	work.AtMe = false
	work.ReplyPreview = ""
	work.ThreadRootPreview = ""
	work.RecentContext = nil
	work.URL = ""
	work.URLs = nil
	if work.UnattributedBody {
		work.Body = ""
		work.Summary = ""
		work.Payload = ""
	} else {
		work.Body = work.AttributedBody
		work.Summary = work.AttributedBody
		work.Payload = work.AttributedBody
	}
	return work
}
