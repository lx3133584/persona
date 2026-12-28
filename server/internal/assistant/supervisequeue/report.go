package supervisequeue

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/textfmt"
)

// DigestDue selects the first deliverable signal from a batch.
type DigestDue struct{ next time.Time }

func (d *DigestDue) Add(at, notBefore, cooldown, batchUntil time.Time, immediate bool) {
	if notBefore.After(at) {
		at = notBefore
	}
	if !immediate {
		if cooldown.After(at) {
			at = cooldown
		}
		if batchUntil.After(at) {
			at = batchUntil
		}
	}
	if d.next.IsZero() || at.Before(d.next) {
		d.next = at
	}
}

func (d DigestDue) Wait(now time.Time) (time.Duration, bool) {
	if d.next.IsZero() {
		return 0, false
	}
	return max(0, d.next.Sub(now)), true
}

// FoldReportTime keeps the latest occurrence time when multiple reports share a queue slot.
// The original key supplies the time for older entries without a saved occurrence time.
func FoldReportTime(oldKey, newKey string, oldLatest, newLatest time.Time) time.Time {
	if oldKey == newKey {
		return laterReportTime(oldLatest, newLatest)
	}
	at := reportTime(newKey, newLatest)
	if at.IsZero() {
		return newLatest
	}
	return laterReportTime(reportTime(oldKey, oldLatest), at)
}

// StaleParkedReport reports whether the current park review already covers the report.
// Questions and delivery-association failures follow their own checks.
func StaleParkedReport(key string, latest, parkedAt time.Time, needsSeparateCheck, progressed bool) bool {
	if parkedAt.IsZero() || needsSeparateCheck || progressed {
		return false
	}
	at := reportTime(key, latest)
	return !at.IsZero() && !at.After(parkedAt)
}

// AdmitInvestigationOptIn refuses findings from a task that keeps none. A read-only task needs no opt-in: its list is
// opened when the findings are recorded.
func AdmitInvestigationOptIn(findings int, readonly, hasInvestigation bool) error {
	if findings > 0 && !readonly && !hasInvestigation {
		return errors.New("report_to_supervisor findings require a task started with multi_issue_report: true")
	}
	return nil
}

func reportTime(key string, latest time.Time) time.Time {
	if !latest.IsZero() {
		return latest
	}
	at, _ := time.Parse(time.RFC3339Nano, key)
	return at
}

func laterReportTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// ReportedLine is a line of a signal's evidence with when it was last reported.
type ReportedLine struct {
	text string
	at   time.Time
}

// ReportedLines is a signal's evidence; at is when all of it was reported if times does not tell for each line (a single
// report, or a signal queued by an older hub).
func ReportedLines(lines []string, times []time.Time, at time.Time) []ReportedLine {
	out := make([]ReportedLine, len(lines))
	for i, text := range lines {
		if out[i] = (ReportedLine{text, at}); len(times) == len(lines) {
			out[i].at = times[i]
		}
	}
	return out
}

// JoinReportEvidence is the distinct evidence of two reports, the newest first: at the queue's limit the oldest goes.
func JoinReportEvidence(old, next []ReportedLine) (lines []string, times []time.Time) {
	all := slices.Concat(next, old)
	slices.SortStableFunc(all, func(a, b ReportedLine) int { return b.at.Compare(a.at) })
	for _, l := range all {
		if len(lines) < 12 && !slices.Contains(lines, l.text) {
			lines, times = append(lines, l.text), append(times, l.at)
		}
	}
	return lines, times
}

func joinEvidence(first, then []string) []string {
	evidence := slices.Clone(first)
	for _, item := range then {
		if !slices.Contains(evidence, item) {
			evidence = append(evidence, item)
		}
	}
	return evidence
}

// EvidenceTime is when a signal's evidence was reported: its latest report's time, else the signal's own.
func EvidenceTime(key string, latest, at time.Time) time.Time {
	return cmp.Or(reportTime(key, latest), at)
}

// ValidReportedGitBranch checks the branch that report_to_supervisor names, before it reaches a git command.
func ValidReportedGitBranch(branch string) bool {
	if branch == "" || len(branch) > 255 || branch == "@" {
		return false
	}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") {
		return false
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.Contains(branch, "@{") || strings.Contains(branch, "\\") {
		return false
	}
	for _, r := range branch {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[", r) {
			return false
		}
	}
	for seg := range strings.SplitSeq(branch, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	return true
}

// ReportRate counts each session's recent reports. Its zero value is ready to use.
type ReportRate struct {
	mu   sync.Mutex
	seen map[[2]string][]time.Time
}

// Allow records a report at now if the session has made fewer than limit reports in the window.
func (r *ReportRate) Allow(machine, session string, now time.Time, limit int, window time.Duration) bool {
	ok, _ := r.AllowRetry(machine, session, now, limit, window)
	return ok
}

// AllowRetry records a report at now if the session has made fewer than limit reports in the window.
// When rejected, retryAfter is the remaining duration until the oldest active timestamp expires.
func (r *ReportRate) AllowRetry(machine, session string, now time.Time, limit int, window time.Duration) (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[[2]string][]time.Time{}
	}
	key := [2]string{machine, session}
	kept := r.seen[key][:0]
	for _, at := range r.seen[key] {
		if now.Sub(at) < window {
			kept = append(kept, at)
		}
	}
	if len(kept) >= limit {
		r.seen[key] = kept
		if len(kept) == 0 {
			return false, window
		}
		oldest := kept[0]
		for _, at := range kept[1:] {
			if at.Before(oldest) {
				oldest = at
			}
		}
		retry := window - now.Sub(oldest)
		if retry < time.Second {
			retry = time.Second
		}
		return false, retry
	}
	r.seen[key] = append(kept, now)
	for other, list := range r.seen {
		if other != key && (len(list) == 0 || now.Sub(list[len(list)-1]) >= window) {
			delete(r.seen, other)
		}
	}
	return true, 0
}

// Release removes one recorded timestamp matching at for machine/session, used when a report is rejected after reservation.
func (r *ReportRate) Release(machine, session string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := [2]string{machine, session}
	list := r.seen[key]
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Equal(at) {
			list = append(list[:i], list[i+1:]...)
			if len(list) == 0 {
				delete(r.seen, key)
			} else {
				r.seen[key] = list
			}
			return
		}
	}
}

// RetryAfterSeconds rounds a positive retry duration up to whole seconds (at least 1).
func RetryAfterSeconds(d time.Duration) int {
	if d <= time.Second {
		return 1
	}
	return int((d + time.Second - 1) / time.Second)
}

// NewReportRateLimitError marks a rate-limited report_to_supervisor call with its retry metadata.
func NewReportRateLimitError(limit int, window time.Duration, retryAfter int) ReportRateLimitError {
	return ReportRateLimitError{limit: limit, window: window, retryAfter: retryAfter}
}

// ReportRateLimitError marks a rate-limited report_to_supervisor call so callers receive structured retry metadata.
type ReportRateLimitError struct {
	limit      int
	window     time.Duration
	retryAfter int
}

func (e ReportRateLimitError) Error() string {
	return fmt.Sprintf("too many reports: at most %d in %d minutes; put what is left into one report later (retry in %ds)",
		e.limit, int(e.window.Minutes()), max(1, e.retryAfter))
}

// RetryAfterSeconds is how long the agent should wait before reporting again.
func (e ReportRateLimitError) RetryAfterSeconds() int {
	return e.retryAfter
}

const reportWaitExample = `{"kind":"blocked","phase":"waiting","text":"Need approval","wait_state":{"waiting_on":"user","wait_target":{"ref":"current chat","kind":"chat"},"reason":"Awaiting approval"}}`

const reportMinimalExample = `{"kind":"progress","text":"...","evidence":["..."]}`

// FormatReportArgsError translates raw JSON unmarshal errors for report_to_supervisor into actionable schema hints.
func FormatReportArgsError(err error) error {
	if err == nil {
		return nil
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		field := strings.TrimSpace(typeErr.Field)
		got := cmpOr(strings.TrimSpace(typeErr.Value), "invalid JSON value")
		switch field {
		case "evidence":
			return fmt.Errorf(`arguments: field "evidence" expects a JSON array of strings, e.g. ["tests passed","https://example.com/pr/1"] (got %s); example: %s`, got, reportMinimalExample)
		case "wait_state.wait_target", "wait_target":
			return fmt.Errorf(`arguments: field "wait_state.wait_target" expects a JSON object {"ref":"...","kind":"chat"} (got %s); example: %s`, got, reportWaitExample)
		case "wait_state":
			return fmt.Errorf(`arguments: field "wait_state" expects a JSON object (got %s); schema: "waiting_on":"user|external|dependency|date" (choose one), "wait_target":{"ref":"..."}, "reason":"..."; example: %s`, got, reportWaitExample)
		case "wait_state.waiting_on", "wait_state.wait_target.kind", "wait_state.wait_target.ref", "wait_state.reason":
			return fmt.Errorf(`arguments: field %q expects a string (got %s); example: %s`, field, got, reportWaitExample)
		case "criteria":
			return fmt.Errorf(`arguments: field "criteria" expects a JSON array of objects [{"number":1,"state":"met","evidence":"..."}] (got %s)`, got)
		case "findings":
			return fmt.Errorf(`arguments: field "findings" expects a JSON array of objects [{"id":"...","summary":"...","next":"...","source":"..."}] (got %s)`, got)
		case "kind":
			return fmt.Errorf(`arguments: field "kind" expects a string: progress, question, blocked or done (got %s); example: %s`, got, reportMinimalExample)
		case "phase":
			return fmt.Errorf(`arguments: field "phase" expects a string: preparing, working, waiting, reviewing or done (got %s)`, got)
		case "step", "steps":
			return fmt.Errorf(`arguments: field %q expects an integer (got %s)`, field, got)
		case "urgent":
			return fmt.Errorf(`arguments: field "urgent" expects a boolean (got %s)`, got)
		case "text", "delivery_pr":
			return fmt.Errorf(`arguments: field %q expects a string (got %s); example: %s`, field, got, reportMinimalExample)
		default:
			if field != "" {
				return fmt.Errorf(`arguments: field %q has invalid JSON type (got %s); example: %s`, field, got, reportMinimalExample)
			}
			return fmt.Errorf(`arguments: expected a JSON object (got %s); example: %s`, got, reportMinimalExample)
		}
	}
	return fmt.Errorf(`arguments: invalid JSON (%v); pass a valid JSON object (or stdin "-" / --json-file), e.g. %s`, err, reportMinimalExample)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// What a message says of the reports it tells as one, in characters: reportWordsMax of all of them together, and no less
// than reportWordsMin of a longer one, however many there are.
const (
	reportWordsMax = 6000
	reportWordsMin = 500
)

// JoinReportWords is what several reports say, one after another. The short ones stay whole and the long ones are cut in
// the middle to share the room that is left. None is left out: a message settles every report it was made of.
func JoinReportWords(words ...string) string {
	const gap, cut = "\n—\n", "\n…\n"
	var said []string
	var sizes []int
	for _, w := range words {
		if w != "" && !slices.Contains(said, w) {
			said, sizes = append(said, w), append(sizes, utf8.RuneCountInString(w))
		}
	}
	slices.Sort(sizes)
	room, each := reportWordsMax-utf8.RuneCountInString(gap)*(len(said)-1), reportWordsMax
	for i, size := range sizes {
		if each = max(room/(len(sizes)-i), reportWordsMin); size > each {
			break
		}
		room -= size
	}
	for i, w := range said {
		if utf8.RuneCountInString(w) > each {
			said[i] = textfmt.ClipMiddle(w, (each-utf8.RuneCountInString(cut))/2)
		}
	}
	return strings.Join(said, gap)
}
