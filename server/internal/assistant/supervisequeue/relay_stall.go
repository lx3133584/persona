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
	since      time.Time // the first of them
	until      time.Time // no try before this
	tries      int
	unanswered bool      // the last of them
	doubt      time.Time // since when nothing says what became of the last try
}

// savedStall is Stall in the saved queue.
type savedStall struct {
	Since      time.Time `json:"since,omitzero"`
	Until      time.Time `json:"until,omitzero"`
	Tries      int       `json:"tries,omitempty"`
	Unanswered bool      `json:"unanswered,omitempty"`
	Doubt      time.Time `json:"doubt,omitzero"`
}

func (s Stall) MarshalJSON() ([]byte, error) {
	return json.Marshal(savedStall{s.since, s.until, s.tries, s.unanswered, s.doubt})
}

func (s *Stall) UnmarshalJSON(b []byte) error {
	var saved savedStall
	err := json.Unmarshal(b, &saved)
	*s = Stall{since: saved.Since, until: saved.Until, tries: saved.Tries, unanswered: saved.Unanswered, doubt: saved.Doubt}
	return err
}

func (s Stall) String() string {
	if !s.doubt.IsZero() {
		return fmt.Sprintf("unknown since %s whether it went in", s.doubt.Format(time.RFC3339))
	}
	return fmt.Sprintf("%d tries failed since %s", s.tries, s.since.Format(time.RFC3339))
}

// Failed is s after another failed try at now: the wait doubles from base up to StallBackoffMax.
func (s Stall) Failed(base time.Duration, now time.Time) Stall {
	if s.since.IsZero() {
		s.since = now.UTC()
	}
	s.tries, s.unanswered = s.tries+1, false
	s.until = now.Add(SetupDelay(base, StallBackoffMax, s.tries)).UTC()
	return s
}

// NoAnswer is s after a try nobody answered, which counts as a failed one.
func (s Stall) NoAnswer(base time.Duration, now time.Time) Stall {
	s = s.Failed(base, now)
	s.unanswered = true
	return s
}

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
	if !stallCounts(failure, err, code) && !(keepsTrying && (failure == FailureRefused || failure == FailureGone)) {
		return nil
	}
	*s = s.Failed(base, now)
	if keepsTrying || !s.Lasting(now) {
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

// StalledQueues are the conversations with a queued message that waits out failed tries, sorted. of is where M keeps them.
func StalledQueues[M any](queue map[string][]M, of func(*M) *Stall) []string {
	var out []string
	for id, q := range queue {
		for i := range q {
			if !of(&q[i]).until.IsZero() {
				out = append(out, id)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// ResumeStalled lets a conversation's messages be tried at once. anew forgets their failed tries too: something about
// the conversation itself changed, or it just took a message. What is unknown of a try stays so.
func ResumeStalled[M any](q []M, of func(*M) *Stall, anew bool) {
	for i := range q {
		if s := of(&q[i]); anew {
			*s = Stall{doubt: s.doubt}
		} else {
			s.until = time.Time{}
		}
	}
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
		if s := of(m); head.tries < of(picked).tries {
			*s = Stall{doubt: s.doubt}
		} else {
			s.until = head.until
		}
	}
	*of(picked) = head
	return q
}

// GivenUpLine tells a message's sender that it was given up after many tries, or that nobody could learn whether it
// arrived; "" for a message refused at once.
func GivenUpLine(lang i18n.Lang, s Stall, tool, to, name, code string) string {
	key := "assistant-conversations.relay_given_up"
	if code == CodeUnconfirmed {
		key = "assistant-conversations.relay_unconfirmed"
	} else if s.tries < StallGiveUpTries {
		return ""
	}
	return i18n.T(lang, key, i18n.Args{"tool": tool, "conversation": name, "id": to, "tries": s.tries, "code": code})
}

// ReturnedText is line, which tells a message's sender that it was not delivered, with the message itself, whole: it left
// the queue, and this copy is what the sender has of it.
func ReturnedText(lang i18n.Lang, line, text string) string {
	if strings.TrimSpace(text) == "" {
		return line
	}
	return line + "\n\n" + i18n.T(lang, "assistant-conversations.relay_returned_text") + "\n" + text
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
