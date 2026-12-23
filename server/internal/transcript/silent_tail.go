package transcript

import (
	"slices"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

const maxTrackedSilentTailSessions = 4096

// FoldSilentSupervisionClosing projects trailing assistant text inside an unpromoted
// supervision_finish(visibility="silent") round into proto.KindThinking on outbound
// client responses. Raw transcript storage stays untouched and the closing sentence
// remains inspectable inside the collapsible supervision trace, while preventing all
// clients (Web, iOS, macOS, including older installed builds) from rendering it as a
// regular assistant chat bubble.
//
// Promoted rounds (notify_user, ask_user, task_review user-facing verdicts, owner
// ask_escalate, supervision_finish visibility="user", level="user", SupervisionUser),
// owner-marked sources (owner_subscribed/owner_quoted), absorbed mid-turn owner replies,
// interrupted rounds, and real error/refusal items are never folded.
func FoldSilentSupervisionClosing(items []proto.Item) []proto.Item {
	if len(items) == 0 {
		return items
	}
	starts := supervisionRoundStarts(items)
	if len(starts) == 0 {
		return items
	}
	var out []proto.Item
	for idx, start := range starts {
		end := len(items)
		if idx+1 < len(starts) {
			end = starts[idx+1]
		}
		round := items[start:end]
		opening := supervisionRoundOpeningInput(round)
		if len(opening) == 0 {
			continue
		}
		if isAbsorbedByUnansweredOwner(items, starts, idx) {
			continue
		}
		if !CompletedSilentSupervisionRound(round) {
			continue
		}
		for j := len(opening); j < len(round); j++ {
			if !foldableSilentAssistantText(round[j]) {
				continue
			}
			if out == nil {
				out = append([]proto.Item(nil), items...)
			}
			out[start+j].Kind = proto.KindThinking
		}
	}
	if out == nil {
		return items
	}
	return out
}

func supervisionRoundStarts(items []proto.Item) []int {
	var starts []int
	for i := range items {
		if supervisionRoundInput(items, i) {
			starts = append(starts, i)
		}
	}
	return starts
}

func openingQueued(opening []proto.Item) bool {
	for _, it := range opening {
		if it.Queued {
			return true
		}
	}
	return false
}

func openingPromoted(opening []proto.Item) bool {
	for _, it := range opening {
		in := it.Injected
		if in == nil {
			in = prompts.ParseInjected(it.Text)
		}
		if it.SupervisionUser || (in != nil && in.State == "supervise" && in.Level == "user") {
			return true
		}
	}
	return false
}

func roundHasOwnerAnswerOrCut(round, opening []proto.Item) bool {
	for _, it := range round[len(opening):] {
		if it.Kind == proto.KindNotice && it.Text == InterruptedNotice {
			return true
		}
		if it.Role == "assistant" && it.Kind == proto.KindText && !it.Narration && !it.CodexHeartbeatQuiet && strings.TrimSpace(it.Text) != "" {
			return true
		}
	}
	return false
}

func isUnansweredOwnerRound(round []proto.Item) bool {
	opening := supervisionRoundOpeningInput(round)
	if len(opening) == 0 {
		return false
	}
	if src := supervisionRoundSource(opening); src != nil && src.Kind != "" {
		return false
	}
	return !roundHasOwnerAnswerOrCut(round, opening)
}

// ownerTyped reports whether an input is the owner's own words: nothing in it names a sender or a source.
func ownerTyped(opening []proto.Item) bool {
	for _, it := range opening {
		if it.From != "" || it.Injected != nil {
			return false
		}
	}
	src := supervisionRoundSource(opening)
	return len(opening) > 0 && (src == nil || src.Kind == "")
}

// wokeAgent reports whether a background task that ended woke the idle agent somewhere in items, which starts a run of its
// own. In Claude Code's record that is a system notice, or the tool result of a subagent's report: neither opens a round here.
func wokeAgent(items []proto.Item) bool {
	return slices.ContainsFunc(items, func(it proto.Item) bool { return it.Wake && !it.Queued })
}

// isAbsorbedByUnansweredOwner reports whether round starts[idx] is a queued input that
// landed while the owner's words in the same run, which opened it or were queued into it,
// still had no assistant reply (walking back across any intermediate queued rounds, but not
// past a background task that woke the agent). When a queued round appears at the start of
// a slice without earlier round context, it fails safe (returns true) so an unanswered
// owner reply before the page cut is never folded or swallowed.
func isAbsorbedByUnansweredOwner(items []proto.Item, starts []int, idx int) bool {
	end := len(items)
	if idx+1 < len(starts) {
		end = starts[idx+1]
	}
	opening := supervisionRoundOpeningInput(items[starts[idx]:end])
	if !openingQueued(opening) {
		return false
	}
	for k := idx - 1; k >= 0; k-- {
		prev := items[starts[k]:starts[k+1]]
		if wokeAgent(prev) {
			return false
		}
		prevOpening := supervisionRoundOpeningInput(prev)
		if len(prevOpening) == 0 {
			continue
		}
		if openingQueued(prevOpening) {
			if roundHasOwnerAnswerOrCut(prev, prevOpening) {
				return false
			}
			if ownerTyped(prevOpening) {
				return true // added to this turn, whoever opened it
			}
			continue
		}
		prevSrc := supervisionRoundSource(prevOpening)
		if prevSrc != nil && prevSrc.Kind != "" {
			return false
		}
		return isUnansweredOwnerRound(prev)
	}
	return !wokeAgent(items[:starts[0]])
}

func foldableSilentAssistantText(it proto.Item) bool {
	if it.Role != "assistant" || it.Kind != proto.KindText {
		return false
	}
	if it.IsError || it.ModelRefusal != nil {
		return false
	}
	trimmed := strings.TrimSpace(it.Text)
	if trimmed == "" || strings.HasPrefix(trimmed, "API Error:") {
		return false
	}
	return true
}

type silentTailKey struct {
	machine string
	session string
}

type silentTailState struct {
	history                  string
	lastSeq                  int
	roundStartSeq            int
	closedSeq                int
	openingItems             []proto.Item
	hasOpening               bool
	inSupervision            bool
	absorbedOwner            bool
	pendingUnansweredOwner   bool
	prevUnansweredBeforeOpen bool
	hadPriorRoundBeforeOpen  bool
	promoted                 bool
	silentFinished           bool
	roundClosed              bool
	nextTurnPending          bool
	turnStartToken           uint64
	toolUses                 map[string]proto.Item
}

// SilentTailTracker tracks per-session active supervision round state on the hub's
// outbound item stream so incremental WebSocket pushes, live session.delta frames,
// and after_seq incremental HTTP polls fold trailing closing text of an unpromoted
// supervision_finish(visibility="silent") round even when the finish receipt arrived
// in an earlier frame.
type SilentTailTracker struct {
	mu       sync.Mutex
	sessions map[silentTailKey]*silentTailState
}

func (t *SilentTailTracker) stateLocked(machine, session string) *silentTailState {
	if t.sessions == nil {
		t.sessions = make(map[silentTailKey]*silentTailState)
	}
	key := silentTailKey{machine: machine, session: session}
	if st, ok := t.sessions[key]; ok {
		return st
	}
	if len(t.sessions) >= maxTrackedSilentTailSessions {
		for k := range t.sessions {
			delete(t.sessions, k)
			if len(t.sessions) < maxTrackedSilentTailSessions {
				break
			}
		}
	}
	st := &silentTailState{}
	t.sessions[key] = st
	return st
}

// Clear drops tracked state for one session (e.g. deleted or cleared conversation).
func (t *SilentTailTracker) Clear(machine, session string) {
	if machine == "" || session == "" {
		return
	}
	t.mu.Lock()
	delete(t.sessions, silentTailKey{machine: machine, session: session})
	t.mu.Unlock()
}

// OnSessionIdle disarms live delta suppression when the session transitions out of
// working into done/idle (important for runtimes like Antigravity that emit no
// turn_duration item), without clearing silentFinished so late-arriving closing items
// on session.items or after_seq still fold cleanly.
func (t *SilentTailTracker) OnSessionIdle(machine, session string) {
	if machine == "" || session == "" {
		return
	}
	t.mu.Lock()
	if st, ok := t.sessions[silentTailKey{machine: machine, session: session}]; ok {
		st.roundClosed = true
	}
	t.mu.Unlock()
}

// OnTurnStart disarms delta suppression when a new send begins on a session so
// streaming deltas for the next turn are never blocked before its input item lands
// (including runtimes such as Antigravity that emit no turn_duration item).
// Call CancelTurnStart with the returned token if session.send turns out to be
// queued, held, or rejected while the previous round is still finishing.
func (t *SilentTailTracker) OnTurnStart(machine, session string) uint64 {
	if machine == "" || session == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.sessions[silentTailKey{machine: machine, session: session}]
	if !ok {
		return 0
	}
	st.turnStartToken++
	st.nextTurnPending = true
	return st.turnStartToken
}

// CancelTurnStart restores suppression state when a send that called OnTurnStart
// did not immediately start a new turn (queued, held, or failed before delivery).
func (t *SilentTailTracker) CancelTurnStart(machine, session string, token uint64) {
	if machine == "" || session == "" || token == 0 {
		return
	}
	t.mu.Lock()
	if st, ok := t.sessions[silentTailKey{machine: machine, session: session}]; ok && st.turnStartToken == token {
		st.nextTurnPending = false
	}
	t.mu.Unlock()
}

// SuppressDelta reports whether live session.delta frames for (machine, session)
// belong to the post-receipt closing tail of an unpromoted silent supervision round.
func (t *SilentTailTracker) SuppressDelta(machine, session string) bool {
	if machine == "" || session == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.sessions[silentTailKey{machine: machine, session: session}]
	if !ok {
		return false
	}
	return st.inSupervision && !st.absorbedOwner && st.silentFinished && !st.promoted && !st.roundClosed && !st.nextTurnPending
}

// SeedLatest updates the tracker from a full latest-tail page (before_seq==0, !more_after)
// so incremental polls or live deltas after reconnect/restart know the active round state.
func (t *SilentTailTracker) SeedLatest(machine, session, history string, items []proto.Item) {
	if machine == "" || session == "" || len(items) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(machine, session)
	lastSeq := items[len(items)-1].Seq
	if history != "" && st.history != "" && history != st.history {
		*st = silentTailState{history: history}
	} else if st.lastSeq > 0 && lastSeq > 0 && lastSeq < st.lastSeq {
		return // older page; never rewind live state
	}
	if history != "" {
		st.history = history
	}
	starts := supervisionRoundStarts(items)
	if len(starts) == 0 {
		if wokeAgent(items) {
			st.hasOpening, st.pendingUnansweredOwner = true, false
		}
		return
	}
	// Replay from the nearest non-queued round before the latest round (if any) so
	// consecutive queued supervision inputs retain accurate pendingUnansweredOwner state.
	fromRound := len(starts) - 1
	for fromRound > 0 {
		end := len(items)
		if fromRound+1 < len(starts) {
			end = starts[fromRound+1]
		}
		if !openingQueued(supervisionRoundOpeningInput(items[starts[fromRound]:end])) {
			break
		}
		fromRound--
	}
	from := starts[fromRound]
	if fromRound == 0 {
		from = 0 // a wake may stand before the first input
	}
	*st = silentTailState{history: st.history}
	t.advanceLocked(st, items[from:], false)
}

// ObservePush advances per-session round state from a live WS session.items push and
// folds any unpromoted silent supervision closing text (both whole-round in this batch
// and cross-frame trailing text arriving after an earlier silent receipt), using the
// tracker's cross-frame owner-absorption state so absorbed owner replies are never folded.
func (t *SilentTailTracker) ObservePush(machine, session, history string, reset bool, items []proto.Item) []proto.Item {
	if len(items) == 0 {
		if reset && machine != "" && session != "" {
			t.Clear(machine, session)
		}
		return items
	}
	if machine == "" || session == "" {
		return FoldSilentSupervisionClosing(items)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(machine, session)
	if reset || (history != "" && st.history != "" && history != st.history) {
		*st = silentTailState{history: history}
	} else if history != "" {
		st.history = history
	}
	return t.advanceLocked(st, items, true)
}

// FoldIncremental folds complete silent supervision rounds inside items and, for any
// leading items before the first new user input (an after_seq/since continuation of an
// already-tracked supervision round), folds trailing closing assistant text while
// respecting seq boundaries, same-prefix silent receipts, promotions, and interrupts.
func (t *SilentTailTracker) FoldIncremental(machine, session, history string, items []proto.Item) []proto.Item {
	out := FoldSilentSupervisionClosing(items)
	if machine == "" || session == "" || len(out) == 0 {
		return out
	}
	prefixEnd := len(out)
	for i := range out {
		if isGenuineRoundBoundary(out, i) {
			prefixEnd = i
			break
		}
	}
	if prefixEnd == 0 {
		return out
	}
	prefix := out[:prefixEnd]
	firstSeq := prefix[0].Seq
	t.mu.Lock()
	st, ok := t.sessions[silentTailKey{machine: machine, session: session}]
	if !ok || !st.inSupervision || st.absorbedOwner || st.promoted {
		t.mu.Unlock()
		return out
	}
	if history != "" && st.history != "" && history != st.history {
		t.mu.Unlock()
		return out
	}
	if firstSeq > 0 && st.roundStartSeq > 0 && firstSeq < st.roundStartSeq {
		t.mu.Unlock()
		return out
	}
	if firstSeq > 0 && st.closedSeq > 0 && firstSeq > st.closedSeq {
		t.mu.Unlock()
		return out
	}
	if st.nextTurnPending && (firstSeq == 0 || (st.lastSeq > 0 && firstSeq > st.lastSeq)) {
		t.mu.Unlock()
		return out
	}
	silentFinished := st.silentFinished
	// Snapshot the current round's toolUses so we can detect silent finish or promotion in this prefix.
	uses := make(map[string]proto.Item, len(st.toolUses)+prefixEnd)
	for id, u := range st.toolUses {
		uses[id] = u
	}
	t.mu.Unlock()

	for _, it := range prefix {
		if it.Kind == proto.KindToolUse && it.ToolUseID != "" {
			uses[it.ToolUseID] = it
		}
		if it.Kind == proto.KindNotice && it.Text == InterruptedNotice {
			return out
		}
		if it.SupervisionUser || (it.Fold != nil && it.Fold.SupervisionUser) {
			return out
		}
	}
	if promotedSupervisionRound(prefix, uses) {
		return out
	}
	if !silentFinished {
		for _, it := range prefix {
			if it.Kind == proto.KindToolResult && !it.IsError && it.ToolUseID != "" {
				if use, ok := uses[it.ToolUseID]; ok {
					name, _ := supervisionToolCall(use)
					if silentSupervisionFinish(name, it) {
						silentFinished = true
						break
					}
				}
			}
		}
	}
	if !silentFinished {
		return out
	}
	var cloned []proto.Item
	for i := 0; i < prefixEnd; i++ {
		if !foldableSilentAssistantText(out[i]) {
			continue
		}
		if cloned == nil {
			cloned = append([]proto.Item(nil), out...)
		}
		cloned[i].Kind = proto.KindThinking
	}
	if cloned == nil {
		return out
	}
	return cloned
}

func openingGroupTraits(opening []proto.Item) (groupSrc *proto.MessageSource, groupRelayID string, groupHasNonImage bool) {
	for _, it := range opening {
		if groupSrc == nil {
			groupSrc = prompts.ItemSource(it)
		}
		if groupRelayID == "" {
			groupRelayID = prompts.RelayMessageID(it.Text)
		}
		if it.Kind != proto.KindImage {
			groupHasNonImage = true
		}
	}
	return groupSrc, groupRelayID, groupHasNonImage
}

func isCrossFrameOpeningContinuation(opening []proto.Item, it proto.Item) bool {
	if len(opening) == 0 || !isSupervisionInputItem(it) {
		return false
	}
	last := opening[len(opening)-1]
	if it.ID == last.ID || !sameSupervisionInputBase(last, it) {
		return false
	}
	groupSrc, groupRelayID, groupHasNonImage := openingGroupTraits(opening)
	return sameSupervisionInputSource(groupSrc, groupRelayID, groupHasNonImage, it)
}

func applyOpeningToState(st *silentTailState, opening []proto.Item, prevUnanswered, hadPrior bool) {
	src := supervisionRoundSource(opening)
	queued := openingQueued(opening)
	st.inSupervision = src != nil && src.Kind == proto.SourceSupervision && !src.OwnerSubscribed && !src.OwnerQuoted
	if queued {
		// Fail safe when a queued supervision input starts with no prior round observed.
		st.absorbedOwner = st.inSupervision && (!hadPrior || prevUnanswered)
		st.pendingUnansweredOwner = prevUnanswered || ownerTyped(opening)
	} else {
		st.absorbedOwner = false
		st.pendingUnansweredOwner = (src == nil || src.Kind == "") && !wokeAgent(opening)
	}
	if openingPromoted(opening) {
		st.promoted = true
		st.silentFinished = false
	}
}

func (t *SilentTailTracker) advanceLocked(st *silentTailState, items []proto.Item, fold bool) []proto.Item {
	var segStarts []int
	segStarts = append(segStarts, 0)
	for i := 1; i < len(items); i++ {
		if isGenuineRoundBoundary(items, i) {
			segStarts = append(segStarts, i)
		}
	}
	var out []proto.Item
	for sIdx, segStart := range segStarts {
		segEnd := len(items)
		if sIdx+1 < len(segStarts) {
			segEnd = segStarts[sIdx+1]
		}
		for i := segStart; i < segEnd; i++ {
			if items[i].Seq > st.lastSeq {
				st.lastSeq = items[i].Seq
			}
		}
		bodyStart := segStart
		if isGenuineRoundBoundary(items, segStart) {
			if segStart == 0 && st.hasOpening && isCrossFrameOpeningContinuation(st.openingItems, items[0]) {
				// Continuation part(s) (e.g. u1#1 text after u1#0 image) of the opening user input across frames.
				bodyStart = segStart + 1
				st.openingItems = append(st.openingItems, items[segStart])
				for bodyStart < segEnd && isCrossFrameOpeningContinuation(st.openingItems, items[bodyStart]) {
					st.openingItems = append(st.openingItems, items[bodyStart])
					bodyStart++
				}
				applyOpeningToState(st, st.openingItems, st.prevUnansweredBeforeOpen, st.hadPriorRoundBeforeOpen)
			} else {
				prevUnanswered := st.pendingUnansweredOwner
				hadPrior := st.hasOpening
				bodyStart = supervisionRoundOpeningEnd(items[:segEnd], segStart)
				if bodyStart <= segStart {
					bodyStart = segStart + 1
				}
				opening := items[segStart:bodyStart]
				st.roundStartSeq = items[segStart].Seq
				st.closedSeq = 0
				st.openingItems = append([]proto.Item(nil), opening...)
				st.hasOpening = true
				st.prevUnansweredBeforeOpen = prevUnanswered
				st.hadPriorRoundBeforeOpen = hadPrior
				st.toolUses = nil
				st.promoted = false
				st.silentFinished = false
				st.roundClosed = false
				st.nextTurnPending = false
				st.turnStartToken = 0
				applyOpeningToState(st, st.openingItems, prevUnanswered, hadPrior)
			}
		}
		for i := bodyStart; i < segEnd; i++ {
			it := items[i]
			if it.Wake && !it.Queued {
				st.hasOpening, st.pendingUnansweredOwner = true, false
			}
			if it.Kind == proto.KindNotice && it.Text == InterruptedNotice {
				st.pendingUnansweredOwner = false
				if st.inSupervision && !st.absorbedOwner {
					st.silentFinished = false
					st.roundClosed = true
					if it.Seq > st.closedSeq {
						st.closedSeq = it.Seq
					}
				}
				continue
			}
			if it.Role == "assistant" && it.Kind == proto.KindText && !it.Narration && !it.CodexHeartbeatQuiet && strings.TrimSpace(it.Text) != "" {
				st.pendingUnansweredOwner = false
			}
			if !st.inSupervision || st.absorbedOwner {
				continue
			}
			if it.Kind == "turn_duration" {
				if end := it.TurnDuration; end != nil && !supervisionRoundMatchesUserItemID(st.openingItems, end.UserItemID) {
					continue // late turn_duration from an earlier input does not close this round
				}
				st.roundClosed = true
				if it.Seq > st.closedSeq {
					st.closedSeq = it.Seq
				}
				continue
			}
			if it.SupervisionUser || (it.Fold != nil && it.Fold.SupervisionUser) {
				st.promoted = true
				st.silentFinished = false
			}
			if it.Kind == proto.KindToolUse && it.ToolUseID != "" {
				if st.toolUses == nil {
					st.toolUses = make(map[string]proto.Item)
				}
				st.toolUses[it.ToolUseID] = it
				continue
			}
			if it.Kind == proto.KindToolResult && !it.IsError && it.ToolUseID != "" {
				if supervisionUserAction([]proto.Item{it}, st.toolUses) {
					st.promoted = true
					st.silentFinished = false
					continue
				}
				if !st.promoted {
					if use, ok := st.toolUses[it.ToolUseID]; ok {
						name, _ := supervisionToolCall(use)
						if silentSupervisionFinish(name, it) {
							st.silentFinished = true
						}
					}
				}
			}
		}
		if fold && st.inSupervision && !st.absorbedOwner && st.silentFinished && !st.promoted {
			for i := bodyStart; i < segEnd; i++ {
				if !foldableSilentAssistantText(items[i]) {
					continue
				}
				if out == nil {
					out = append([]proto.Item(nil), items...)
				}
				out[i].Kind = proto.KindThinking
			}
		}
	}
	if out == nil {
		return items
	}
	return out
}

func isGenuineRoundBoundary(items []proto.Item, i int) bool {
	return supervisionRoundInput(items, i)
}
