package supervisequeue

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/rpc"
)

const (
	// StallBackoffMax caps the wait between tries of a message that keeps failing.
	StallBackoffMax = time.Hour
	// StallGiveUpAfter and StallGiveUpTries: a message is given up once it has failed this many times in a row over at
	// least this long. Both count: a manager that was off for the time has not tried, and a few quick tries are no proof.
	StallGiveUpAfter = 2 * time.Hour
	StallGiveUpTries = 8
	// BroadResumeLimit is how many times in BroadResumeWindow a change that names no conversation (a computer read its
	// launchers again, a profile was saved) may send a held conversation's messages before their time.
	BroadResumeLimit  = 3
	BroadResumeWindow = time.Hour
)

// CodeOriginUnattested is what the manager calls a node's refusal to resume a conversation whose origin was not
// attested. The node says it in plain text, without a code, and its refusal stands: the message only stops asking.
const CodeOriginUnattested = "origin_unattested"

// CodeUnconfirmed is why a message is given up when nobody could learn what became of it: it may have gone in.
const CodeUnconfirmed = "unconfirmed"

// ErrUnconfirmed ends such a message.
var ErrUnconfirmed = &rpc.Error{Code: CodeUnconfirmed, Message: "no try of it was confirmed"}

// Stall is a queued message's failed tries in a row, and how long it has been unknown whether a try went in. It is saved
// with the message, so neither a manager's restart nor a change elsewhere starts the count again.
type Stall struct {
	since      time.Time // the first of them; without any, when the conversation was set right during a try (ResumeStalled)
	until      time.Time // no try before this
	tries      int
	unanswered bool      // the last of them
	doubt      time.Time // since when nothing says what became of the last try
	// waited is how long the message was held, in all, for a computer that was still getting the conversation's launcher
	// ready. Only waits it asked for count: the time a computer was off is none.
	waited time.Duration
	passed bool // later messages do not wait for it (Passed)
}

// savedStall is Stall in the saved queue.
type savedStall struct {
	Since      time.Time     `json:"since,omitzero"`
	Until      time.Time     `json:"until,omitzero"`
	Tries      int           `json:"tries,omitempty"`
	Unanswered bool          `json:"unanswered,omitempty"`
	Doubt      time.Time     `json:"doubt,omitzero"`
	Waited     time.Duration `json:"waited,omitempty"`
	Passed     bool          `json:"passed,omitempty"`
}

func (s Stall) MarshalJSON() ([]byte, error) {
	return json.Marshal(savedStall{s.since, s.until, s.tries, s.unanswered, s.doubt, s.waited, s.passed})
}

func (s *Stall) UnmarshalJSON(b []byte) error {
	var saved savedStall
	err := json.Unmarshal(b, &saved)
	*s = Stall{saved.Since, saved.Until, saved.Tries, saved.Unanswered, saved.Doubt, saved.Waited, saved.Passed}
	return err
}

func (s Stall) String() string {
	if !s.doubt.IsZero() {
		return fmt.Sprintf("unknown since %s whether it went in", s.doubt.Format(time.RFC3339))
	}
	if s.tries == 0 {
		return fmt.Sprintf("held %s for a launcher that is not ready", s.waited)
	}
	return fmt.Sprintf("%d tries failed since %s", s.tries, s.since.Format(time.RFC3339))
}

// Waited is s after a try at now that found the conversation's launcher not ready yet, as in the first minute after its
// node restarted. That is no failed try: the next one follows soon, and only the time spent waiting ends it.
func (s Stall) Waited(base time.Duration, now time.Time) Stall {
	gap := DeliveryQueuedGap(s.waited, base, 0)
	s.waited, s.until = s.waited+gap, now.Add(gap).UTC()
	return s
}

// WaitedOut reports whether the message was held for a launcher that is not ready for so long that it is not tried again.
func (s Stall) WaitedOut() bool { return s.waited > StallGiveUpAfter }

// Failed is s after another failed try at now: the wait doubles from base up to StallBackoffMax.
func (s Stall) Failed(base time.Duration, now time.Time) Stall {
	if s.tries == 0 {
		s.since = now.UTC()
	}
	s.tries, s.unanswered = s.tries+1, false
	s.until = now.Add(SetupDelay(base, StallBackoffMax, s.tries)).UTC()
	return s
}

// NoAnswer is s after a try nobody answered, which counts as a failed one.
func (s Stall) NoAnswer(base time.Duration, now time.Time) Stall {
	s = s.Failed(base, now)
	s.unanswered, s.passed = true, true
	return s
}

// Passed reports whether later messages stop waiting for this one: it was sent again, and nobody answered that either. It is
// kept and tried as before, and who has to hear that it did not arrive is told in its own time (Lasting).
func (s Stall) Passed() bool { return s.passed }

// EndsUnanswered reports whether the message is not tried again although its last try is known not to have gone in: nobody answered
// that one, after as many as Lasting takes. A try that was answered goes by its answer (Fail).
func (s Stall) EndsUnanswered(now time.Time) bool { return s.unanswered && s.Lasting(now) }

// Remaining is how long the message still waits at now.
func (s Stall) Remaining(now time.Time) time.Duration {
	if s.until.IsZero() {
		return 0
	}
	return max(s.until.Sub(now), 0)
}

// Lasting reports whether the message is not tried again.
func (s Stall) Lasting(now time.Time) bool {
	return s.tries >= StallGiveUpTries && now.Sub(s.since) >= StallGiveUpAfter
}

// Looked notes what a look for the message's last try found, and returns the wait before the next one. unknown: it may
// have gone in, so it is only looked for, ever more rarely.
func (s *Stall) Looked(unknown bool, now time.Time, gap time.Duration) time.Duration {
	switch {
	case !unknown:
		s.doubt = time.Time{}
		return gap
	case s.doubt.IsZero():
		s.doubt = now.UTC()
	case s.Lost(now):
		return StallBackoffMax // only what nobody could be told of is looked for this long
	}
	return DeliveryQueuedGap(now.Sub(s.doubt), gap, 0)
}

// Lost reports whether nothing could be learned of the message's last try for so long that it is looked for no more.
func (s Stall) Lost(now time.Time) bool {
	return !s.doubt.IsZero() && now.Sub(s.doubt) >= StallGiveUpAfter
}

// Rounded is s as it reads back from JSON, for comparing.
func (s Stall) Rounded() Stall {
	s.since, s.until, s.doubt = s.since.Round(0).UTC(), s.until.Round(0).UTC(), s.doubt.Round(0).UTC()
	return s
}

// Fail counts a failed try with err at now. It returns the refusal the message ends with once the failure has lasted, nil
// while it is tried again. A message that keeps trying has nobody else to go to: whatever it is refused with counts, and it
// waits the longest gap, for good.
func (s *Stall) Fail(base time.Duration, now time.Time, failure int, err error, keepsTrying bool) error {
	code := ""
	if re := (*rpc.Error)(nil); errors.As(err, &re) {
		code = re.Code
	}
	over := false
	switch {
	case failure == FailureBusy && code == devicewire.CodeDeadline: // the node ran out of time getting the launcher ready, and sent nothing
		*s = s.Waited(base, now)
		over = s.WaitedOut()
	case stallCounts(failure, err, code) || keepsTrying && (failure == FailureRefused || failure == FailureGone):
		*s = s.Failed(base, now)
		over = s.Lasting(now)
	}
	if keepsTrying || !over {
		return nil
	}
	if code == "" {
		code = "delivery_failed"
		if strings.Contains(err.Error(), "manager origin attestation unavailable") {
			code = CodeOriginUnattested
		}
	}
	return &rpc.Error{Code: code, Message: err.Error()}
}

// stallCounts reports whether a failed try says that the conversation cannot take messages as things stand: its
// launcher or setup is missing, its process does not start, its node refuses to resume it. A conversation that is busy,
// a computer that is away or restarting and a try in doubt say nothing about later tries.
func stallCounts(failure int, err error, code string) bool {
	switch failure {
	case FailureSetup, FailureLocal:
		return true
	case FailureNotNow:
		return !IsOfflineRelayError(err, code, assistantwire.CodeMachineOffline) && !errors.Is(err, rpc.ErrNotSent) && !errors.Is(err, rpc.ErrNotWritten) &&
			!slices.Contains([]string{devicewire.CodeNodeReconnecting, assistantwire.CodeNodeClosed, assistantwire.CodeCodexWriterBusy, assistantwire.CodeConversationBusy}, code)
	}
	return false
}

// Counts reports whether a failed try counts against a message that only one conversation can take and that no queue keeps.
// As in one, a conversation that is busy, a computer that is away and a try in doubt say nothing about later tries.
func Counts(failure int, err error) bool {
	code, _ := ErrorCode(err)
	switch failure {
	case FailureRefused, FailureGone:
		return true
	case FailureBusy: // but for a launcher that was not ready in time
		return code == devicewire.CodeDeadline
	}
	return stallCounts(failure, err, code)
}

// StalledQueues are the conversations with a queued message that waits before its next try, sorted. of is where M keeps them.
// named is among them with any message at all once it was set right (ResumeStalled).
func StalledQueues[M any](queue map[string][]M, of func(*M) *Stall, named string, setRight bool) []string {
	var out []string
	for id, q := range queue {
		for i := range q {
			if !of(&q[i]).until.IsZero() || setRight && id == named {
				out = append(out, id)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// ResumeStalled lets a conversation's messages be tried at once. setRight: the conversation itself was given another launcher
// or model at now. What became of the tries before that says nothing any more, not even that nobody could learn it: each
// message is looked for and, where it did not go in, tried again before anything ends it. A change that only may help, such as
// a computer that reports its launchers, or a process that runs ends the wait and forgets nothing. trying: the first of them
// is under way, and HeadSetRight has to see it, also when that is its first try and nothing was counted yet.
func ResumeStalled[M any](q []M, of func(*M) *Stall, setRight, trying bool, now time.Time) {
	for i := range q {
		if s := of(&q[i]); setRight {
			*s = Stall{passed: s.passed}
			if trying && i == 0 {
				s.since = now.UTC()
			}
		} else {
			s.until = time.Time{}
		}
	}
}

// ResumeOthers lets what waits behind a message that the conversation just took be tried at once. Their failed tries are
// forgotten, but not those of one that later messages passed: that the conversation takes others says nothing about it, or it
// would never be given up. What is unknown of a try stays so.
func ResumeOthers[M any](q []M, of func(*M) *Stall) {
	for i := range q {
		if s := of(&q[i]); s.passed {
			s.until = time.Time{}
		} else {
			*s = Stall{doubt: s.doubt}
		}
	}
}

// begunAnew reports whether the count of a message picked with s began again meanwhile, head being its stall now: that one
// says when, and counts nothing.
func (s Stall) begunAnew(head Stall) bool {
	return head.tries == 0 && !head.since.IsZero() && (s.tries != 0 || !head.since.Equal(s.since))
}

// HeadStall keeps what a change elsewhere did to the wait of q's head since it was picked (ResumeStalled): that makes it no
// other message, so picked takes the stall it has now. since are copies with what became of it meanwhile: their wait ends
// too, and their tries stay counted unless the change began the count again. It returns q.
func HeadStall[M any](q []M, of func(*M) *Stall, picked *M, since ...*M) []M {
	if len(q) == 0 || of(&q[0]).Rounded() == of(picked).Rounded() {
		return q
	}
	head := *of(&q[0])
	for _, m := range since {
		if s := of(m); of(picked).begunAnew(head) {
			*s = Stall{since: head.since, passed: s.passed}
		} else {
			s.until = head.until
		}
	}
	*of(picked) = head
	return q
}

// HeadSetRight reports whether the conversation was set right (ResumeStalled) since q's head was picked. picked and msg, a copy
// with what became of the try, then take the count that began again: that try ends nothing, however it went.
func HeadSetRight[M any](q []M, of func(*M) *Stall, picked, msg *M) bool {
	if len(q) == 0 || !of(picked).begunAnew(*of(&q[0])) {
		return false
	}
	HeadStall(q, of, picked, msg)
	return true
}

// superviseTool is a supervision message's tool. Persona wrote it, so the conversation that gets it back never sent it.
const superviseTool = "supervise"

// GivenUpLine tells a message's sender, or who can act on a supervision message, that it was given up after many tries, or
// that nobody could learn whether it arrived; "" for a message refused at once.
func GivenUpLine(lang i18n.Lang, s Stall, tool, to, name, code string) string {
	unconfirmed, supervision := code == CodeUnconfirmed, tool == superviseTool
	key := "assistant-conversations.relay_given_up"
	switch {
	case code == CodeNotInTime:
		key = "assistant-conversations.relay_not_in_time"
	case code == CodeNotSeenInTime:
		key = "assistant-conversations.relay_not_seen_in_time"
	case code == CodeTakenBack:
		key = "assistant-conversations.relay_taken_back"
	case !unconfirmed && !s.WaitedOut() && s.tries < StallGiveUpTries:
		return ""
	case supervision && unconfirmed:
		key = "assistant-conversations.supervision_unconfirmed"
	case supervision:
		key = "assistant-conversations.supervision_given_up"
	case unconfirmed:
		key = "assistant-conversations.relay_unconfirmed"
	case s.WaitedOut():
		key = "assistant-conversations.relay_not_ready"
	}
	return i18n.T(lang, key, i18n.Args{"tool": tool, "conversation": name, "id": to, "tries": s.tries, "code": code, "hours": int(ReturnAfter.Hours())})
}

// ReturnedText is line, which says that a message of kind tool was not delivered (GivenUpLine), with the message itself,
// whole: it left the queue, and this copy is what is left of it.
func ReturnedText(lang i18n.Lang, tool, line, text string) string {
	if strings.TrimSpace(text) == "" {
		return line
	}
	quote := "assistant-conversations.relay_returned_text"
	if tool == superviseTool {
		quote = "assistant-conversations.supervision_returned_text"
	}
	return line + "\n\n" + i18n.T(lang, quote) + "\n" + text
}

// ReturnedUnread is what is said, and under which name, to one that may not have what a supervision message says: that it
// did not arrive, or that nobody could tell. Nothing is taken from the message, its tasks or its conversation.
func ReturnedUnread(lang i18n.Lang, code string) (title, text string) {
	return i18n.T(lang, "assistant-conversations.relay_delivery_failed"), i18n.T(lang, "assistant-conversations.supervision_returned_unread", i18n.Args{"code": code})
}

// broadResumes counts the early tries changes elsewhere gave one conversation.
type broadResumes struct {
	since time.Time
	n     int
}

// Resume ends the waits a change may end: of the conversations with a setup failure (ClearMatching) and of the stalled
// ones that match. A change that names no conversation does so BroadResumeLimit times in BroadResumeWindow for each, so a
// computer that reports its launchers every few seconds does not restart a held message's tries every few seconds.
func (t *SetupTracker) Resume(named string, now time.Time, stalled []string, match func(conv, machine string) bool) (convs, machines []string) {
	may := map[string]bool{}
	allowed := func(conv, machine string) bool {
		if !match(conv, machine) {
			return false
		}
		if named != "" {
			return true
		}
		if _, asked := may[conv]; !asked {
			may[conv] = t.allowBroadResume(conv, now)
		}
		return may[conv]
	}
	stalled = slices.DeleteFunc(stalled, func(conv string) bool { return !allowed(conv, t.Machine(conv)) })
	convs, machines = t.ClearMatching(named, allowed)
	for _, conv := range stalled {
		if !slices.Contains(convs, conv) {
			convs, machines = append(convs, conv), append(machines, "")
		}
	}
	return convs, machines
}

// allowBroadResume reports whether a change that names no conversation may send conv's messages before their time.
func (t *SetupTracker) allowBroadResume(conv string, now time.Time) bool {
	if ToolSetupCode(t.entries[conv].code) {
		return false // ClearMatching: such a change says nothing about a runtime's tools
	}
	r := t.resumes[conv]
	if r.since.IsZero() || now.Sub(r.since) >= BroadResumeWindow {
		r = broadResumes{since: now}
	}
	if r.n >= BroadResumeLimit {
		return false
	}
	r.n++
	if t.resumes == nil {
		t.resumes = map[string]broadResumes{}
	}
	t.resumes[conv] = r
	return true
}
