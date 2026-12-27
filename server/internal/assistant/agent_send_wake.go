package assistant

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/agentwait"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistant/turnread"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

var agentSendOfflineGrace = 2 * time.Minute
var agentSendWaitTTL = 6 * time.Hour

func agentSendSettledWaitTTL() time.Duration {
	maxBatch := time.Duration(maxSupervisionBatchMinutes)*time.Minute + time.Hour
	if agentSendWaitTTL > maxBatch {
		return agentSendWaitTTL
	}
	return maxBatch
}

type agentSendWaitKey struct {
	Supervisor string
	TodoID     string
}

type agentSendHandledKey struct {
	Supervisor string
	Ref        SessionRef
}

type agentSendTurnCoveredKey struct {
	Supervisor string
	TodoID     string
	Ref        SessionRef
	InputID    string
}

type agentSendTurnCoverage struct {
	TodoID   string
	Ref      SessionRef
	InputIDs []string
	At       time.Time
}

type agentSendRetractedKey struct {
	ID  string
	Key string
}

type agentSendWaitTracker struct {
	mu                  sync.Mutex
	epoch               uint64
	batches             map[agentSendWaitKey]*agentSendWaitBatch
	handledAt           map[agentSendHandledKey]time.Time
	todoHandledAt       map[agentSendWaitKey]time.Time
	turnCovered         map[agentSendTurnCoveredKey]time.Time
	retracted           map[agentSendRetractedKey]time.Time
	pendingRetractTodos map[string]time.Time
}

type agentSendWaitBatch struct {
	targets        map[SessionRef]*agentSendWaitTarget
	lastSentAt     time.Time
	lastActivityAt time.Time
	epoch          uint64
	supervised     bool
	// Keep the settled targets while the wake can still be retracted and expanded by another send.
	wakeKey string
}

type agentSendWaitTarget struct {
	sentAt            time.Time
	disconnectedAt    time.Time
	inputID           string
	baselineRev       int64
	baselineUpdatedAt time.Time
	label             string
	sawWorking        bool
	unverifiedAt      time.Time // a newer stop was observed, but its reply cannot be attributed to this input
	settled           bool
	settledAt         time.Time
	outcome           string
	answer            agentSendAnswer // what its turn ended with, when it replied to inputID
	alertKey          string          // non-empty once a standalone incomplete alert was emitted while siblings remained unsettled
}

// agentSendAnswer is what an Agent answered (agentwait.AnswerOf); Cut says that Text leaves some of it out.
type agentSendAnswer struct {
	Text string `json:"text,omitempty"`
	Cut  bool   `json:"cut,omitempty"`
}

func agentSendAnswerOf(reply proto.Item) (a agentSendAnswer) {
	a.Text, a.Cut = agentwait.AnswerOf(reply)
	return a
}

// turnInputIDsOfItems extracts the non-queued user ClientMsgID values consumed by the turn represented by items.
// Queued follow-up inputs and any unanswered trailing user prompt after a closing turn_duration are excluded so a
// later send is never misattributed to an earlier turn.
func turnInputIDsOfItems(items []proto.Item) []string {
	if len(items) == 0 {
		return nil
	}
	endIdx := -1
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Kind == "turn_duration" || (items[i].Kind == proto.KindNotice && items[i].Text == userStoppedNotice) {
			endIdx = i
			break
		}
	}
	if endIdx >= 0 {
		hasLaterAssistant := false
		for _, it := range items[endIdx+1:] {
			if it.Role == "assistant" {
				hasLaterAssistant = true
				break
			}
		}
		if !hasLaterAssistant {
			items = items[:endIdx]
		} else {
			items = items[endIdx+1:]
		}
	}
	_, slice := splitLastTurn(items)
	var out []string
	for _, it := range slice {
		if it.Role != "user" || it.Queued || it.Withdrawn || it.ToolUseID != "" {
			continue
		}
		id := strings.TrimSpace(it.ClientMsgID)
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func (s *Service) hasActiveAgentSendWaitFor(todoID, machine, session string) bool {
	if todoID == "" || machine == "" || session == "" {
		return false
	}
	canon := s.canonical(machine)
	w := &s.tasks.agentSendWaits
	w.mu.Lock()
	for key, batch := range w.batches {
		if key.TodoID != todoID || !batch.supervised {
			continue
		}
		for ref := range batch.targets {
			if ref.SessionID == session && s.canonical(ref.MachineID) == canon {
				w.mu.Unlock()
				return true
			}
		}
	}
	w.mu.Unlock()
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, g := range b.pending {
		if g.Kind != sigAgentSendReplies || !g.AgentSendSupervised || g.Todo != todoID {
			continue
		}
		for _, t := range g.AgentSendTargets {
			if t.SessionID == session && s.canonical(t.MachineID) == canon {
				return true
			}
		}
	}
	return false
}

type reportCallProofKey struct{}

// reportCallInputIDs uses the original call, not the turn active when a queued report is replayed.
// Older transcripts without a single matching call and timestamp cannot prove coverage.
func reportCallInputIDs(items []proto.Item, args json.RawMessage, reportedAt time.Time) []string {
	payload := func(raw json.RawMessage) []byte {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || fields == nil {
			return nil
		}
		for key := range fields {
			switch strings.ToLower(key) {
			case "report_id", "reported_at", "report_todo_id":
				delete(fields, key)
			}
		}
		b, _ := json.Marshal(fields)
		return b
	}
	want := payload(args)
	if want == nil || reportedAt.IsZero() {
		return nil
	}
	match := -1
	for i, it := range items {
		if it.Role != "assistant" || it.ToolUseID == "" || it.TS.IsZero() || it.TS.After(reportedAt) || reportedAt.Sub(it.TS) > 2*time.Minute ||
			!bytes.Equal(payload(workerReportArguments(it)), want) {
			continue
		}
		if match >= 0 {
			return nil // Identical calls within the receipt window cannot be assigned safely.
		}
		match = i
	}
	if match < 0 {
		return nil
	}
	return turnInputIDsOfItems(items[:match+1])
}

func (s *Service) agentSendProofItems(ctx context.Context, machine, session string) []proto.Item {
	if machine == "" || session == "" {
		return nil
	}
	var res struct {
		Items []proto.Item `json:"items"`
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.call(cctx, machine, DeviceSessionItems, map[string]any{"session_id": session, "turns": 3}, &res); err != nil {
		return nil
	}
	return res.Items
}

// completedAgentSendInputs includes only transcript turns that actually ended, by input with what each ended with. An
// unrelated stop or a queued follow-up must not settle a send which the runtime has not yet consumed.
func completedAgentSendInputs(sess proto.Session, items []proto.Item) map[string]agentSendAnswer {
	out := map[string]agentSendAnswer{}
	add := func(turn []proto.Item) {
		for _, id := range turnInputIDsOfItems(turn) {
			out[id] = agentSendAnswerOf(turnread.ReplyItem(turn))
		}
	}
	start := 0
	for i, it := range items {
		if it.Kind != "turn_duration" {
			continue
		}
		turn := items[start:i]
		if reply := turnread.ReplyItem(turn); reply.Role != "" && !reply.Narration && !reply.IsError && reply.ModelRefusal == nil {
			add(turn)
		}
		start = i + 1
	}
	_, tail := splitLastTurn(items[start:])
	if end, ok := turnEndForSession(sess, tail); ok && strings.HasPrefix(end.Key, "reply:") {
		add(tail)
	}
	return out
}

func (s *Service) agentSendCompletionProof(machine string, sess proto.Session) map[string]agentSendAnswer {
	if (sess.Status != proto.StatusIdle && sess.Status != proto.StatusDone) || agentSendNeedsYou(&sess) || agentSendTurnOutcome(sess) != "replied" {
		return nil
	}
	w := &s.tasks.agentSendWaits
	w.mu.Lock()
	var need bool
	for _, batch := range w.batches {
		if t := batch.targets[SessionRef{MachineID: machine, SessionID: sess.SessionID}]; t != nil && t.inputID != "" && !t.settled {
			need = true
			break
		}
	}
	w.mu.Unlock()
	if !need {
		return nil
	}
	return completedAgentSendInputs(sess, s.agentSendProofItems(context.Background(), machine, sess.SessionID))
}

func isAgentSendAlertSignal(g superviseSignal) bool {
	return g.Kind == sigAgentSendReplies && (g.AgentSendAlert || strings.HasPrefix(g.Key, "alert:"))
}

// agentWaitPoll is how often the inline wait of agent_send, agent_start and task_plan (agentwait.Wait) reads the
// agent; tests shorten it. agentWaitResult is the wait's outcome under the name agent_send_wake_test.go uses.
var agentWaitPoll = agentwait.PollInterval

type agentWaitResult = agentwait.Result

func fixedWaitTarget(machine, session string) agentwait.Target {
	return func(context.Context) (string, string, error) { return machine, session, nil }
}

func (s *Service) waitAgentReply(ctx context.Context, receipt, inputID string, wait time.Duration, target agentwait.Target) string {
	text, _ := s.waitAgentReplyWithOutcome(ctx, receipt, inputID, wait, target)
	return text
}

func (s *Service) waitAgentReplyWithOutcome(ctx context.Context, receipt, inputID string, wait time.Duration, target agentwait.Target) (string, *agentwait.Result) {
	return agentwait.Wait(ctx, s, receipt, inputID, wait, agentWaitPoll, target, questionSummary)
}

func shouldTrackAgentSendWake(text string, attachments int, obs *agentwait.Result) bool {
	if attachments == 0 && exitText(text) {
		return false
	}
	return obs == nil || obs.State == "" || obs.State == "timeout" || obs.State == "unavailable"
}

func (w *agentSendWaitTracker) nextEpochLocked() uint64 {
	w.epoch++
	return w.epoch
}

func (w *agentSendWaitTracker) markRetractedLocked(g superviseSignal, at time.Time) {
	if g.Kind != sigAgentSendReplies || g.Key == "" {
		return
	}
	if w.retracted == nil {
		w.retracted = make(map[agentSendRetractedKey]time.Time)
	}
	if at.IsZero() {
		at = time.Now()
	}
	w.retracted[agentSendRetractedKey{ID: g.id(), Key: g.Key}] = at
}

func (w *agentSendWaitTracker) isRetractedLocked(g superviseSignal) bool {
	if g.Kind != sigAgentSendReplies || g.Key == "" || len(w.retracted) == 0 {
		return false
	}
	_, ok := w.retracted[agentSendRetractedKey{ID: g.id(), Key: g.Key}]
	return ok
}

func (w *agentSendWaitTracker) recordHandledLocked(supervisor string, ref SessionRef, at time.Time) {
	if supervisor == "" || ref.MachineID == "" || ref.SessionID == "" {
		return
	}
	if w.handledAt == nil {
		w.handledAt = make(map[agentSendHandledKey]time.Time)
	}
	key := agentSendHandledKey{Supervisor: supervisor, Ref: ref}
	if prev, ok := w.handledAt[key]; !ok || at.After(prev) {
		w.handledAt[key] = at
	}
}

func (w *agentSendWaitTracker) recordTodoHandledLocked(supervisor, todoID string, at time.Time) {
	if todoID == "" {
		return
	}
	if w.todoHandledAt == nil {
		w.todoHandledAt = make(map[agentSendWaitKey]time.Time)
	}
	key := agentSendWaitKey{Supervisor: supervisor, TodoID: todoID}
	if prev, ok := w.todoHandledAt[key]; !ok || at.After(prev) {
		w.todoHandledAt[key] = at
	}
}

func (w *agentSendWaitTracker) isTodoHandledLocked(g superviseSignal) bool {
	if g.Todo == "" || len(w.todoHandledAt) == 0 {
		return false
	}
	if at, ok := w.todoHandledAt[agentSendWaitKey{Supervisor: "", TodoID: g.Todo}]; ok && !at.Before(g.At) {
		return true
	}
	if g.To != "" {
		if at, ok := w.todoHandledAt[agentSendWaitKey{Supervisor: g.To, TodoID: g.Todo}]; ok && !at.Before(g.At) {
			return true
		}
	}
	return false
}

func (w *agentSendWaitTracker) targetHandledLocked(supervisor string, signalAt time.Time, t agentSendWakeTarget) bool {
	if supervisor == "" || len(w.handledAt) == 0 {
		return false
	}
	at, ok := w.handledAt[agentSendHandledKey{
		Supervisor: supervisor,
		Ref:        SessionRef{MachineID: t.MachineID, SessionID: t.SessionID},
	}]
	if !ok {
		return false
	}
	if !t.SentAt.IsZero() && at.Before(t.SentAt) {
		return false
	}
	settled := t.SettledAt
	if settled.IsZero() {
		settled = signalAt
	}
	return !at.Before(settled)
}

func (w *agentSendWaitTracker) unreadTargetsLocked(supervisor string, signalAt time.Time, targets []agentSendWakeTarget) []agentSendWakeTarget {
	unread := make([]agentSendWakeTarget, 0, len(targets))
	for _, t := range targets {
		if !w.targetHandledLocked(supervisor, signalAt, t) {
			unread = append(unread, t)
		}
	}
	return unread
}

// supersedes reports whether t was sent after what a answers: a belongs to a round that is over.
func (t *agentSendWaitTarget) supersedes(a agentSendWakeTarget) bool {
	return t.sentAt.After(a.SentAt) && (t.inputID == "" || t.inputID != a.InputID)
}

// keepsAnswers reports whether the answers in g keep their time when the lead writes to another Agent: they wait for the
// batch interval, or did until it was switched off. Any other later send withdraws g as a whole.
func (s *Service) keepsAnswers(g superviseSignal) bool {
	return len(g.AgentSendTargets) > 0 && !isAgentSendAlertSignal(g) && (g.batchReleased || s.supervisionDigestPolicy(context.Background()).Batch > 0)
}

// lastRoundLocked is what g tells without the answers that a later send supersedes.
func (w *agentSendWaitTracker) lastRoundLocked(g superviseSignal, keeps bool) []agentSendWakeTarget {
	batch := w.batches[agentSendWaitKey{Supervisor: g.To, TodoID: g.Todo}]
	if batch == nil || !keeps || !batch.supervised {
		return g.AgentSendTargets
	}
	return slices.DeleteFunc(slices.Clone(g.AgentSendTargets), func(a agentSendWakeTarget) bool {
		asked := batch.targets[SessionRef{MachineID: a.MachineID, SessionID: a.SessionID}]
		return asked != nil && asked.supersedes(a)
	})
}

func (w *agentSendWaitTracker) allRefsHandledLocked(supervisor string, signalAt time.Time, refs []SessionRef) bool {
	if supervisor == "" || len(refs) == 0 || len(w.handledAt) == 0 {
		return false
	}
	for _, ref := range refs {
		at, ok := w.handledAt[agentSendHandledKey{Supervisor: supervisor, Ref: ref}]
		if !ok || at.Before(signalAt) {
			return false
		}
	}
	return true
}

func (s *Service) trackAgentSendReplyWait(ctx context.Context, self, machine string, pre proto.Session, sentAt time.Time, inputIDs ...string) {
	inputID := ""
	if len(inputIDs) > 0 {
		inputID = inputIDs[0]
	}
	key := agentSendWaitKey{Supervisor: self}
	supervised := false
	if t, ok := s.taskOf(ctx, machine, pre.SessionID); ok {
		owner := t.Origin
		if t.Supervision != nil {
			owner = s.effectiveSupervisor(ctx, s.settings(ctx), t)
			supervised = t.Supervision.Supervisor != "" && owner == self
		}
		if owner == self {
			key.TodoID = t.ID
		}
	}
	ref := SessionRef{MachineID: machine, SessionID: pre.SessionID}
	// Answers that wait for the batch interval keep their place and their time; only ref's old one is taken out.
	keep := supervised && s.supervisionDigestPolicy(ctx).Batch > 0
	var waiting superviseSignal
	if keep {
		waiting = s.waitingAnswers(ctx, self, key.TodoID)
	}
	w := &s.tasks.agentSendWaits
	var retracts, flushed []superviseSignal
	w.mu.Lock()
	flushed = w.pruneLocked(sentAt)
	if w.batches == nil {
		w.batches = make(map[agentSendWaitKey]*agentSendWaitBatch)
	}
	batch := w.batches[key]
	if batch == nil {
		batch = &agentSendWaitBatch{targets: make(map[SessionRef]*agentSendWaitTarget)}
		w.batches[key] = batch
		if !w.isRetractedLocked(waiting) {
			batch.takeAnswers(waiting, ref)
		}
	}
	if target := batch.targets[ref]; target != nil {
		if sentAt.Before(target.sentAt) {
			w.mu.Unlock()
			for _, g := range flushed {
				s.signal(g)
			}
			return // an older concurrent send finished its call after the newer send registered
		}
		w.retractAlertKeyLocked(key, batch, target.alertKey, sentAt, &retracts)
	}
	if oldWakeKey := batch.wakeKey; !keep && oldWakeKey != "" && !strings.HasPrefix(oldWakeKey, "alert:") {
		old := superviseSignal{Todo: key.TodoID, Kind: sigAgentSendReplies, To: self, Key: oldWakeKey}
		w.markRetractedLocked(old, sentAt)
		retracts = append(retracts, old)
	} else {
		// Retire only the old replaceable normal slot, never independently keyed abnormal events.
		retracts = append(retracts, superviseSignal{Todo: key.TodoID, Kind: sigAgentSendReplies, To: self})
	}
	batch.epoch, batch.wakeKey = w.nextEpochLocked(), ""
	batch.supervised = key.TodoID != "" && supervised
	if sentAt.After(batch.lastSentAt) {
		batch.lastSentAt = sentAt
	}
	if sentAt.After(batch.lastActivityAt) {
		batch.lastActivityAt = sentAt
	}
	batch.targets[ref] = &agentSendWaitTarget{
		sentAt: sentAt, inputID: inputID, baselineRev: pre.Rev, baselineUpdatedAt: pre.UpdatedAt, label: agentLabel(pre),
	}
	flushed = append(flushed, batch.abnormalAlertSignalsLocked(key, w)...)
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	if keep {
		s.consumePendingAgentSendReplyTarget(self, ref, sentAt, false, &agentSendWaitTarget{sentAt: sentAt, inputID: inputID})
	}
	for _, g := range flushed {
		s.signal(g)
	}
}

func (t *agentSendWaitTarget) settle(outcome string, now time.Time) {
	t.settled, t.outcome, t.settledAt = true, outcome, now
}

func agentSendTurnOutcome(sess proto.Session) string {
	if err, kind := latestTurnError(sess); err != "" || kind != "" {
		return "interrupted"
	}
	return "replied"
}

func formatAgentSendTargetDetail(t agentSendWakeTarget) string {
	return fmt.Sprintf("%s (%s/%s): %s", clip(oneLine(t.Label), 80), t.MachineID, t.SessionID, t.Outcome)
}

func formatAgentSendTargets(targets []agentSendWakeTarget) (detail string, incomplete bool, at time.Time, sorted []agentSendWakeTarget) {
	sorted = slices.Clone(targets)
	slices.SortFunc(sorted, func(a, b agentSendWakeTarget) int {
		if d := cmp.Compare(formatAgentSendTargetDetail(a), formatAgentSendTargetDetail(b)); d != 0 {
			return d
		}
		if d := cmp.Compare(a.MachineID, b.MachineID); d != 0 {
			return d
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
	details := make([]string, 0, len(sorted))
	for _, t := range sorted {
		if t.SettledAt.After(at) {
			at = t.SettledAt
		}
		incomplete = incomplete || t.Outcome != "replied"
		details = append(details, formatAgentSendTargetDetail(t))
	}
	return strings.Join(details, "; "), incomplete, at, sorted
}

// waitingAnswers is what waits to tell supervisor that Agents of todo answered, without the answers it had meanwhile.
func (s *Service) waitingAnswers(ctx context.Context, supervisor, todo string) superviseSignal {
	id := superviseSignal{Todo: todo, Kind: sigAgentSendReplies, To: supervisor}.id()
	b, r := &s.supervise, &s.relays
	b.mu.Lock()
	g, ok := b.pending[id]
	b.mu.Unlock()
	if !ok { // the digest has it, or it was not restored yet
		r.mu.Lock()
		if s.relayLocked(ctx) {
			g, ok = r.st.SupervisePending[id]
		}
		r.mu.Unlock()
	}
	if ok {
		g, _ = s.agentSendReplyStillValid(g, false)
	}
	return g
}

// takeAnswers has a new batch know the answers that g still has to tell, but for asked's: after a restart, or hours later, the
// tracker knows of none, and the next answer takes g's place.
func (b *agentSendWaitBatch) takeAnswers(g superviseSignal, asked SessionRef) {
	for _, a := range g.AgentSendTargets {
		if ref := (SessionRef{MachineID: a.MachineID, SessionID: a.SessionID}); ref != asked {
			b.targets[ref] = &agentSendWaitTarget{
				sentAt: a.SentAt, inputID: a.InputID, label: a.Label, settled: true, settledAt: a.SettledAt, outcome: a.Outcome, answer: a.Answer,
			}
		}
	}
}

func (b *agentSendWaitBatch) completedSignal(key agentSendWaitKey) (superviseSignal, bool) {
	if b.wakeKey != "" || len(b.targets) == 0 {
		return superviseSignal{}, false
	}
	for _, target := range b.targets {
		if !target.settled {
			return superviseSignal{}, false
		}
	}
	targets := make([]agentSendWakeTarget, 0, len(b.targets))
	for ref, target := range b.targets {
		if target.alertKey != "" {
			continue // already emitted as an immediate standalone alert
		}
		targets = append(targets, agentSendWakeTarget{
			MachineID: ref.MachineID,
			SessionID: ref.SessionID,
			InputID:   target.inputID,
			Label:     target.label,
			Outcome:   target.outcome,
			SentAt:    target.sentAt,
			SettledAt: target.settledAt,
			Answer:    target.answer,
		})
	}
	if len(targets) == 0 {
		return superviseSignal{}, false
	}
	detail, incomplete, at, sorted := formatAgentSendTargets(targets)
	if at.After(b.lastActivityAt) {
		b.lastActivityAt = at
	}
	b.wakeKey = fmt.Sprintf("%d@%d", b.lastSentAt.UnixNano(), b.epoch)
	if incomplete {
		b.wakeKey = "alert:" + b.wakeKey
		for _, target := range b.targets {
			if target.alertKey == "" {
				target.alertKey = b.wakeKey
			}
		}
	}
	return superviseSignal{
		Todo: key.TodoID, To: key.Supervisor, Kind: sigAgentSendReplies, At: at,
		Key: b.wakeKey, Detail: detail, AgentSendIncomplete: incomplete, AgentSendAlert: incomplete, AgentSendSupervised: b.supervised,
		AgentSendTargets: sorted,
	}, true
}

// abnormalAlertSignalsLocked emits immediate standalone signals for any abnormal (non-"replied") target in a multi-target
// batch while sibling targets are still unsettled, so an offline/interrupted/needs_you failure is never held behind a
// slow or hung peer. w.mu is held.
func (b *agentSendWaitBatch) abnormalAlertSignalsLocked(key agentSendWaitKey, w *agentSendWaitTracker) []superviseSignal {
	hasUnsettled := false
	for _, target := range b.targets {
		if !target.settled {
			hasUnsettled = true
			break
		}
	}
	if !hasUnsettled {
		return nil
	}
	refs := make([]SessionRef, 0, len(b.targets))
	for ref, target := range b.targets {
		if target.settled && target.outcome != "replied" && target.alertKey == "" {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	slices.SortFunc(refs, func(a, b SessionRef) int {
		if d := cmp.Compare(a.MachineID, b.MachineID); d != 0 {
			return d
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
	out := make([]superviseSignal, 0, len(refs))
	for _, ref := range refs {
		target := b.targets[ref]
		target.alertKey = fmt.Sprintf("alert:%s/%s:%d@%d", ref.MachineID, ref.SessionID, target.sentAt.UnixNano(), w.nextEpochLocked())
		wt := agentSendWakeTarget{
			MachineID: ref.MachineID,
			SessionID: ref.SessionID,
			InputID:   target.inputID,
			Label:     target.label,
			Outcome:   target.outcome,
			SentAt:    target.sentAt,
			SettledAt: target.settledAt,
			Answer:    target.answer,
		}
		detail, incomplete, at, sorted := formatAgentSendTargets([]agentSendWakeTarget{wt})
		if at.After(b.lastActivityAt) {
			b.lastActivityAt = at
		}
		out = append(out, superviseSignal{
			Todo: key.TodoID, To: key.Supervisor, Kind: sigAgentSendReplies, At: at,
			Key: target.alertKey, Detail: detail, AgentSendIncomplete: incomplete,
			AgentSendAlert: true, AgentSendSupervised: b.supervised, AgentSendTargets: sorted,
		})
	}
	return out
}

func (s *Service) noteAgentSendReplyObserved(machine string, sess proto.Session, now time.Time) {
	ref := SessionRef{MachineID: machine, SessionID: sess.SessionID}
	canonRef := SessionRef{MachineID: s.canonical(machine), SessionID: sess.SessionID}
	consumed := s.agentSendCompletionProof(machine, sess)
	w := &s.tasks.agentSendWaits
	var retracts, wakes []superviseSignal
	w.mu.Lock()
	wakes = append(wakes, w.pruneLocked(now)...)
	for key, batch := range w.batches {
		target := batch.targets[ref]
		if target == nil || target.settled || now.Before(target.sentAt) {
			continue
		}
		outcome := agentSendTurnOutcome(sess)
		if agentSendNeedsYou(&sess) {
			outcome = "needs_you"
		}
		answer, ended := consumed[target.inputID]
		if outcome == "replied" && target.inputID != "" && !ended {
			target.unverifiedAt = now
			continue
		}
		if batch.supervised && outcome == "replied" && w.isTargetTurnCoveredLocked(key.Supervisor, key.TodoID, canonRef, target.inputID, target.sentAt) {
			w.removeBatchTargetLocked(key, batch, ref, now, &retracts, &wakes)
			continue
		}
		target.settle(outcome, now)
		target.answer = answer
		if now.After(batch.lastActivityAt) {
			batch.lastActivityAt = now
		}
		if g, ok := batch.completedSignal(key); ok {
			wakes = append(wakes, g)
		} else {
			wakes = append(wakes, batch.abnormalAlertSignalsLocked(key, w)...)
		}
	}
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	for _, g := range wakes {
		s.signal(g)
	}
}

func agentSendNeedsYou(sess *proto.Session) bool {
	return sess.Status == proto.StatusBlocked || sess.State == proto.StateNeedsYou || sess.PendingInteractions > 0
}

func (t *agentSendWaitTarget) reconcile(sess *proto.Session, now time.Time, consumed map[string]agentSendAnswer, disconnected bool) bool {
	if !disconnected {
		t.disconnectedAt = time.Time{}
	}
	if sess != nil && sess.Status == proto.StatusWorking {
		t.sawWorking = true
		return false
	}
	if sess != nil && agentSendNeedsYou(sess) {
		t.settle("needs_you", now)
		return true
	}
	if sess == nil || sess.Status == proto.StatusOffline {
		anchor := t.sentAt
		if disconnected {
			if t.disconnectedAt.IsZero() {
				t.disconnectedAt = now
			}
			anchor = t.disconnectedAt
		}
		if now.Sub(anchor) < agentSendOfflineGrace {
			return false
		}
		t.settle("offline", now)
		return true
	}
	if !t.sawWorking && sess.Rev <= t.baselineRev && !sess.UpdatedAt.After(t.baselineUpdatedAt) {
		return false // an unchanged idle row can still be the one from before the send
	}
	switch sess.Status {
	case proto.StatusDone, proto.StatusIdle:
		outcome := agentSendTurnOutcome(*sess)
		answer, ended := consumed[t.inputID]
		if outcome == "replied" && t.inputID != "" && !ended {
			t.unverifiedAt = now
			return false
		}
		t.settle(outcome, now)
		t.answer = answer
	case proto.StatusInterrupted:
		t.settle("interrupted", now)
	}
	return t.settled
}

func (s *Service) reconcileAgentSendReplyWaits(machine string, list []proto.Session, now time.Time) {
	s.reconcileAgentSendReplyWaitsOnMachine(machine, list, now, false)
}

func (s *Service) reconcileAgentSendReplyWaitsOnMachine(machine string, list []proto.Session, now time.Time, disconnected bool) {
	consumed := make(map[string]map[string]agentSendAnswer)
	for _, row := range list {
		if ids := s.agentSendCompletionProof(machine, row); len(ids) > 0 {
			consumed[row.SessionID] = ids
		}
	}
	w := &s.tasks.agentSendWaits
	var retracts, wakes []superviseSignal
	var listed map[string]*proto.Session
	w.mu.Lock()
	for key, batch := range w.batches {
		settled := false
		var absorbed []SessionRef
		for ref, target := range batch.targets {
			if ref.MachineID != machine || target.settled || now.Before(target.sentAt) {
				continue
			}
			if listed == nil {
				listed = make(map[string]*proto.Session, len(list))
				for i := range list {
					if !list[i].IsDeleted() {
						listed[list[i].SessionID] = &list[i]
					}
				}
			}
			if target.reconcile(listed[ref.SessionID], now, consumed[ref.SessionID], disconnected) {
				if now.After(batch.lastActivityAt) {
					batch.lastActivityAt = now
				}
				canonRef := SessionRef{MachineID: s.canonical(ref.MachineID), SessionID: ref.SessionID}
				if batch.supervised && target.outcome == "replied" && w.isTargetTurnCoveredLocked(key.Supervisor, key.TodoID, canonRef, target.inputID, target.sentAt) {
					absorbed = append(absorbed, ref)
				} else {
					settled = true
				}
			}
		}
		for _, ref := range absorbed {
			if w.batches[key] == nil {
				break
			}
			w.removeBatchTargetLocked(key, batch, ref, now, &retracts, &wakes)
		}
		if settled && w.batches[key] != nil {
			if g, ok := batch.completedSignal(key); ok {
				wakes = append(wakes, g)
			} else {
				wakes = append(wakes, batch.abnormalAlertSignalsLocked(key, w)...)
			}
		}
	}
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	for _, g := range wakes {
		s.signal(g)
	}
}

// sweepAgentSendReplyWaits reuses cached rows: the node sends no new event for an unchanged inventory, even after
// an offline target has passed its grace period or a fast turn has ended before its send registered.
func (s *Service) sweepAgentSendReplyWaits(now time.Time) {
	w := &s.tasks.agentSendWaits
	w.mu.Lock()
	machines := map[string]bool{}
	for _, batch := range w.batches {
		for ref, target := range batch.targets {
			if !target.settled {
				machines[ref.MachineID] = true
			}
		}
	}
	w.mu.Unlock()
	if s.devs == nil {
		s.pruneExpiredAgentSendWaits(now)
		return
	}
	for machine := range machines {
		if s.devs.ConnectedAt(machine).IsZero() {
			s.reconcileAgentSendReplyWaitsOnMachine(machine, nil, now, true)
		} else if list, ok := s.devs.Sessions(machine); ok {
			s.reconcileAgentSendReplyWaits(machine, list, now)
		}
	}
	s.pruneExpiredAgentSendWaits(now)
}

// pruneLocked expires stale in-memory tracker entries. For unsettled batches hitting agentSendWaitTTL, any already-settled
// targets and observed but unattributed replies without a prior alert are flushed before the batch is dropped. Settled batches dropped past settledTTL are never marked retracted so durable outbox
// wakes waiting on long backoff remain valid. w.mu is held.
func (w *agentSendWaitTracker) pruneLocked(now time.Time) []superviseSignal {
	settledTTL := agentSendSettledWaitTTL()
	var flushed []superviseSignal
	for key, batch := range w.batches {
		if batch.wakeKey != "" {
			anchor := batch.lastActivityAt
			if anchor.IsZero() {
				anchor = batch.lastSentAt
			}
			if now.Sub(anchor) >= settledTTL {
				delete(w.batches, key)
			}
			continue
		}
		if now.Sub(batch.lastSentAt) >= agentSendWaitTTL {
			waitingForOfflineGrace := false
			for _, target := range batch.targets {
				if !target.settled && !target.disconnectedAt.IsZero() {
					waitingForOfflineGrace = true
					break
				}
			}
			if waitingForOfflineGrace {
				continue
			}
			var settledTargets []agentSendWakeTarget
			for ref, target := range batch.targets {
				if target.alertKey != "" {
					continue
				}
				outcome, settledAt := target.outcome, target.settledAt
				if !target.settled {
					if target.unverifiedAt.IsZero() {
						continue
					}
					outcome, settledAt = "reply unverified", target.unverifiedAt
				}
				settledTargets = append(settledTargets, agentSendWakeTarget{
					MachineID: ref.MachineID,
					SessionID: ref.SessionID,
					InputID:   target.inputID,
					Label:     target.label,
					Outcome:   outcome,
					SentAt:    target.sentAt,
					SettledAt: settledAt,
					Answer:    target.answer,
				})
			}
			if len(settledTargets) > 0 {
				detail, incomplete, at, sorted := formatAgentSendTargets(settledTargets)
				if at.IsZero() {
					at = now
				}
				wakeKey := fmt.Sprintf("timeout:%d@%d", batch.lastSentAt.UnixNano(), w.nextEpochLocked())
				if incomplete {
					wakeKey = "alert:" + wakeKey
				}
				flushed = append(flushed, superviseSignal{
					Todo: key.TodoID, To: key.Supervisor, Kind: sigAgentSendReplies, At: at,
					Key: wakeKey, Detail: detail, AgentSendIncomplete: incomplete, AgentSendSupervised: batch.supervised, AgentSendAlert: incomplete,
					AgentSendTargets: sorted,
				})
			}
			delete(w.batches, key)
		}
	}
	for key, at := range w.handledAt {
		if now.Sub(at) >= settledTTL {
			delete(w.handledAt, key)
		}
	}
	for key, at := range w.todoHandledAt {
		if now.Sub(at) >= settledTTL {
			delete(w.todoHandledAt, key)
		}
	}
	for key, at := range w.retracted {
		if now.Sub(at) >= settledTTL {
			delete(w.retracted, key)
		}
	}
	for id, at := range w.pendingRetractTodos {
		if now.Sub(at) >= settledTTL {
			delete(w.pendingRetractTodos, id)
		}
	}
	for key, at := range w.turnCovered {
		if now.Sub(at) >= settledTTL {
			delete(w.turnCovered, key)
		}
	}
	return flushed
}

// turnCoversAgentSendReply reports whether g is a richer same-turn supervision signal (report_to_supervisor or
// review/idle turn end) that supersedes a redundant non-error agent_send_replies wake for the same turn.
func turnCoversAgentSendReply(g superviseSignal) bool {
	switch g.Kind {
	case sigReview, sigIdle, sigUnjudged, sigInterrupted, sigHandoffResult:
		return true
	case sigReport:
		return g.Report == upReportDone || g.Report == upReportBlocked || g.Report == upReportQuestion
	}
	return false
}

func (w *agentSendWaitTracker) recordTurnCoveredLocked(supervisor, todoID string, ref SessionRef, inputIDs []string, at time.Time) {
	if supervisor == "" || todoID == "" || ref.MachineID == "" || ref.SessionID == "" || len(inputIDs) == 0 {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	if w.turnCovered == nil {
		w.turnCovered = make(map[agentSendTurnCoveredKey]time.Time)
	}
	for _, id := range inputIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		key := agentSendTurnCoveredKey{Supervisor: supervisor, TodoID: todoID, Ref: ref, InputID: id}
		if prev, ok := w.turnCovered[key]; !ok || at.After(prev) {
			w.turnCovered[key] = at
		}
	}
}

func (w *agentSendWaitTracker) isTargetTurnCoveredLocked(supervisor, todoID string, ref SessionRef, inputID string, sentAt time.Time) bool {
	if supervisor == "" || todoID == "" || ref.MachineID == "" || ref.SessionID == "" || inputID == "" || len(w.turnCovered) == 0 {
		return false
	}
	at, ok := w.turnCovered[agentSendTurnCoveredKey{Supervisor: supervisor, TodoID: todoID, Ref: ref, InputID: inputID}]
	return ok && !at.Before(sentAt)
}

// turnCoverageForSignal extracts exact same-turn coverage proof (todoID, canonical SessionRef, consumed InputIDs, at)
// from a covering supervision signal. Signals without verified TurnInputIDs never match, ensuring cross-turn sends on
// the same worker session are never misattributed or silently dropped.
func (s *Service) turnCoverageForSignal(g superviseSignal) (agentSendTurnCoverage, bool) {
	if !turnCoversAgentSendReply(g) || g.Todo == "" || g.Machine == "" || g.Session == "" || len(g.TurnInputIDs) == 0 {
		return agentSendTurnCoverage{}, false
	}
	ref := SessionRef{MachineID: s.canonical(g.Machine), SessionID: g.Session}
	at := g.At
	if at.IsZero() {
		at = time.Now()
	}
	return agentSendTurnCoverage{TodoID: g.Todo, Ref: ref, InputIDs: g.TurnInputIDs, At: at}, true
}

func (s *Service) collectSignalTurnCoverages(signals []superviseSignal) []agentSendTurnCoverage {
	var out []agentSendTurnCoverage
	for _, g := range signals {
		if cov, ok := s.turnCoverageForSignal(g); ok {
			out = append(out, cov)
		}
	}
	return out
}

// coalesceCoveredAgentSendReplies produces a narrowed render view for a delivery batch when the same batch carries a
// covering turn-end or report signal with verified TurnInputIDs matching a supervised non-error ("replied") target's
// InputID. It never mutates tracker or outbox state; callers must only ACK/retire absorbed replies and record turn
// coverage after physical/transcript delivery is confirmed.
func (s *Service) coalesceCoveredAgentSendReplies(to string, entries []prompts.SuperviseEntry, kept []superviseSignal) ([]prompts.SuperviseEntry, []superviseSignal, []superviseSignal) {
	if len(entries) != len(kept) || !slices.ContainsFunc(kept, func(g superviseSignal) bool { return g.Kind == sigAgentSendReplies }) {
		return entries, kept, nil
	}
	coverages := s.collectSignalTurnCoverages(kept)
	var outEntries []prompts.SuperviseEntry
	var outKept, absorbed []superviseSignal
	for i, g := range kept {
		covered := g.Kind == sigAgentSendReplies && !isAgentSendAlertSignal(g) && g.AgentSendSupervised &&
			g.Todo != "" && (g.To == "" || g.To == to) && len(g.AgentSendTargets) > 0
		for _, target := range g.AgentSendTargets {
			if !covered || target.Outcome != "replied" || target.InputID == "" || !slices.ContainsFunc(coverages, func(c agentSendTurnCoverage) bool {
				return c.TodoID == g.Todo && c.Ref.MachineID == s.canonical(target.MachineID) && c.Ref.SessionID == target.SessionID &&
					!c.At.Before(target.SentAt) && slices.Contains(c.InputIDs, target.InputID)
			}) {
				covered = false
				break
			}
		}
		if covered {
			absorbed = append(absorbed, g)
			continue
		}
		// Keep a partial match intact until delivery, including on the durable queue and its retries.
		outEntries = append(outEntries, entries[i])
		outKept = append(outKept, g)
	}
	if len(absorbed) == 0 {
		return entries, kept, nil
	}
	return outEntries, outKept, absorbed
}

// recordConfirmedTurnCoverage records exact same-turn InputID coverage ONLY after physical or transcript delivery of the
// covering signals to recipient to is confirmed (relayDelivered, sendToLeader == nil, leaderDelivered). It never runs on
// queue admission, holdMainBackground, refusal, or dedup-empty paths.
func (s *Service) recordConfirmedTurnCoverage(to string, signals []superviseSignal) {
	s.noteFinishTold(to, signals, time.Now().UTC())
	if to == "" || len(signals) == 0 {
		return
	}
	coverages := s.collectSignalTurnCoverages(signals)
	if len(coverages) == 0 {
		return
	}
	w := &s.tasks.agentSendWaits
	var retracts, wakes []superviseSignal
	w.mu.Lock()
	for _, cov := range coverages {
		wakes = append(wakes, w.pruneLocked(cov.At)...)
		w.recordTurnCoveredLocked(to, cov.TodoID, cov.Ref, cov.InputIDs, cov.At)
		key := agentSendWaitKey{Supervisor: to, TodoID: cov.TodoID}
		batch := w.batches[key]
		if batch == nil || !batch.supervised {
			continue
		}
		for r, target := range batch.targets {
			canon := SessionRef{MachineID: s.canonical(r.MachineID), SessionID: r.SessionID}
			if canon != cov.Ref {
				continue
			}
			// Only remove targets already observed as "replied" for the exact covered InputID. Unsettled targets stay
			// tracked so any offline/interrupted/needs_you outcome still emits its immediate alert, while a later
			// "replied" observation for that same InputID sees w.turnCovered and is absorbed cleanly.
			if target.settled && target.outcome == "replied" && target.inputID != "" &&
				slices.Contains(cov.InputIDs, target.inputID) && !cov.At.Before(target.sentAt) {
				w.removeBatchTargetLocked(key, batch, r, cov.At, &retracts, &wakes)
			}
			break
		}
	}
	w.mu.Unlock()
	for _, r := range retracts {
		s.retractSuperviseSignal(r)
	}
	for _, wake := range wakes {
		s.signal(wake)
	}
	for _, cov := range coverages {
		s.consumePendingRepliedAgentSendTarget(to, cov.TodoID, cov.Ref, cov.InputIDs, cov.At)
	}
}

func (s *Service) narrowAgentSendSignalReplied(g superviseSignal, supervisor, todoID string, ref SessionRef, inputIDs []string, at time.Time, nextEpoch func() uint64) (superviseSignal, bool, bool) {
	if g.Kind != sigAgentSendReplies || isAgentSendAlertSignal(g) || !g.AgentSendSupervised {
		return superviseSignal{}, false, false
	}
	if supervisor == "" || todoID == "" || ref.MachineID == "" || ref.SessionID == "" || len(inputIDs) == 0 || len(g.AgentSendTargets) == 0 {
		return superviseSignal{}, false, false
	}
	if g.Todo != todoID || (g.To != "" && g.To != supervisor) {
		return superviseSignal{}, false, false
	}
	remaining := make([]agentSendWakeTarget, 0, len(g.AgentSendTargets))
	removed := false
	for _, t := range g.AgentSendTargets {
		sameSession := s.canonical(t.MachineID) == ref.MachineID && t.SessionID == ref.SessionID
		if sameSession && t.Outcome == "replied" && t.InputID != "" &&
			slices.Contains(inputIDs, t.InputID) && (t.SentAt.IsZero() || !at.Before(t.SentAt)) {
			removed = true
			continue
		}
		remaining = append(remaining, t)
	}
	if !removed {
		return superviseSignal{}, false, false
	}
	if len(remaining) == 0 {
		return superviseSignal{}, true, true
	}
	detail, incomplete, latestAt, sorted := formatAgentSendTargets(remaining)
	narrowed := g
	narrowed.Key = fmt.Sprintf("%s~%d", g.Key, nextEpoch())
	narrowed.Detail = detail
	narrowed.AgentSendIncomplete = incomplete
	narrowed.AgentSendTargets = sorted
	narrowed.PendingPredecessors = nil
	if !latestAt.IsZero() {
		narrowed.At = latestAt
	}
	return narrowed, true, false
}

func singleAgentSendSessionID(g superviseSignal) string {
	if len(g.AgentSendTargets) == 1 {
		return g.AgentSendTargets[0].SessionID
	}
	if len(g.AgentSendTargets) > 1 {
		return ""
	}
	if refs := parseAgentSendDetailRefs(g.Detail); len(refs) == 1 {
		return refs[0].SessionID
	}
	return ""
}

// consumePendingRepliedAgentSendTarget narrows or retracts already-pending/durable non-error supervised
// sigAgentSendReplies entries for the exact recipient, to-do, worker session, and InputID superseded by a confirmed
// delivered sigReport/sigReview/sigIdle signal.
func (s *Service) consumePendingRepliedAgentSendTarget(supervisor, todoID string, ref SessionRef, inputIDs []string, at time.Time) {
	if supervisor == "" || todoID == "" || ref.MachineID == "" || ref.SessionID == "" || len(inputIDs) == 0 {
		return
	}
	b := &s.supervise
	w := &s.tasks.agentSendWaits
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()

	markAndNext := func(old superviseSignal) func() uint64 {
		return func() uint64 {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.markRetractedLocked(old, at)
			return w.nextEpochLocked()
		}
	}
	markRetracted := func(old superviseSignal) {
		w.mu.Lock()
		w.markRetractedLocked(old, at)
		w.mu.Unlock()
	}

	type narrowedEntry struct {
		oldKey string
		rep    superviseSignal
	}
	narrowedByID := map[string]narrowedEntry{}
	deletedByID := map[string]superviseSignal{}
	for id, cur := range b.pending {
		if cur.Kind != sigAgentSendReplies || isAgentSendAlertSignal(cur) || !cur.AgentSendSupervised || cur.Todo != todoID || cur.To != supervisor {
			continue
		}
		narrowed, changed, drop := s.narrowAgentSendSignalReplied(cur, supervisor, todoID, ref, inputIDs, at, markAndNext(cur))
		if !changed {
			continue
		}
		markRetracted(cur)
		b.forgetToldLocked(cur)
		if drop {
			delete(b.pending, id)
			clearEmptyBatchBucketLocked(b, cur.batchTo)
			deletedByID[id] = cur
		} else {
			b.pending[id] = narrowed
			narrowedByID[id] = narrowedEntry{oldKey: cur.Key, rep: narrowed}
		}
	}

	r := &s.relays
	r.mu.Lock()
	if s.relayLocked(context.Background()) && len(r.st.SupervisePending) > 0 {
		previous := maps.Clone(r.st.SupervisePending)
		next := maps.Clone(previous)
		dirty := false
		for id, cur := range next {
			if cur.Kind != sigAgentSendReplies || isAgentSendAlertSignal(cur) || !cur.AgentSendSupervised || cur.Todo != todoID || cur.To != supervisor {
				continue
			}
			if entry, ok := narrowedByID[id]; ok && cur.Key == entry.oldKey {
				next[id] = entry.rep
				dirty = true
				continue
			}
			if del, ok := deletedByID[id]; ok && cur.Key == del.Key {
				delete(next, id)
				dirty = true
				continue
			}
			narrowed, changed, drop := s.narrowAgentSendSignalReplied(cur, supervisor, todoID, ref, inputIDs, at, markAndNext(cur))
			if !changed {
				continue
			}
			markRetracted(cur)
			b.forgetToldLocked(cur)
			if drop {
				delete(next, id)
			} else {
				next[id] = narrowed
			}
			dirty = true
		}
		if dirty {
			if len(next) == 0 {
				next = nil
			}
			r.st.SupervisePending = next
			if err := s.saveRelayLocked(); err != nil {
				r.st.SupervisePending = previous
				s.logf("supervise: could not retract covered agent_send_replies: %v", err)
			}
		}
	}
	r.mu.Unlock()
}

func (s *Service) pruneExpiredAgentSendWaits(now time.Time) {
	w := &s.tasks.agentSendWaits
	w.mu.Lock()
	flushed := w.pruneLocked(now)
	w.mu.Unlock()
	for _, g := range flushed {
		s.signal(g)
	}
}

func agentSendTimeAfterBaseline(target *agentSendWaitTarget, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	if !target.baselineUpdatedAt.IsZero() {
		return at.After(target.baselineUpdatedAt)
	}
	return !at.Before(target.sentAt)
}

func agentReadHasInputBefore(items []proto.Item, endIdx int, inputID string) bool {
	if inputID == "" {
		return false
	}
	seen := false
	for i := 0; i < endIdx && i < len(items); i++ {
		it := items[i]
		if it.Role != "user" {
			continue
		}
		if it.ClientMsgID == inputID {
			seen = true
		} else if seen && it.Kind == proto.KindText {
			return false
		}
	}
	return seen
}

func agentReadInputStillUnanswered(items []proto.Item, inputID string) bool {
	if inputID == "" {
		return false
	}
	idx := -1
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Role == "user" && items[i].ClientMsgID == inputID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	for _, it := range items[idx+1:] {
		switch {
		case it.Kind == "turn_duration",
			it.Kind == proto.KindNotice && it.Text == userStoppedNotice,
			it.Role == "assistant" && it.Kind == proto.KindText && !it.Narration && strings.TrimSpace(it.Text) != "",
			it.Role == "user" && it.Kind == proto.KindText && it.ClientMsgID != inputID:
			return false
		}
	}
	return true
}

func agentReadTranscriptCompleted(target *agentSendWaitTarget, sess proto.Session, items []proto.Item) bool {
	if len(items) == 0 {
		return false
	}
	if end, closed := turnEndOf(items); closed {
		if target.inputID != "" && agentReadHasInputBefore(items, len(items), target.inputID) {
			return true
		}
		return agentSendTimeAfterBaseline(target, end.At)
	}
	if sess.Status == proto.StatusWorking {
		return false
	}
	if sess.Status != proto.StatusDone && sess.Status != proto.StatusIdle {
		return false
	}
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		switch {
		case it.Kind == proto.KindNotice && it.Text != userStoppedNotice && !it.Wake && it.Task == nil && it.Injected == nil:
			continue
		case it.Kind == proto.KindText && it.Role == "assistant" && !it.Narration && strings.TrimSpace(it.Text) != "":
			if target.inputID != "" && agentReadHasInputBefore(items, i, target.inputID) {
				return true
			}
			return agentSendTimeAfterBaseline(target, it.TS)
		default:
			return false
		}
	}
	return false
}

// agentReadObservedReply reports whether reading (sess, items) at readAt observed a settled or
// completed outcome for target rather than peeking mid-turn before the reply exists.
func agentReadObservedReply(target *agentSendWaitTarget, sess proto.Session, items []proto.Item, readAt time.Time) bool {
	if target.settled {
		return true
	}
	if readAt.Before(target.sentAt) {
		return false
	}
	if target.inputID != "" && agentReadInputStillUnanswered(items, target.inputID) &&
		!agentSendNeedsYou(&sess) && sess.Status != proto.StatusInterrupted {
		return false
	}
	if agentReadTranscriptCompleted(target, sess, items) {
		return true
	}
	if sess.Status == proto.StatusWorking {
		target.sawWorking = true
		return false
	}
	if agentSendNeedsYou(&sess) {
		return true
	}
	if sess.Status == proto.StatusOffline {
		return readAt.Sub(target.sentAt) >= agentSendOfflineGrace
	}
	if !target.sawWorking && sess.Rev <= target.baselineRev && !sess.UpdatedAt.After(target.baselineUpdatedAt) {
		return false
	}
	switch sess.Status {
	case proto.StatusDone, proto.StatusIdle, proto.StatusInterrupted:
		return true
	}
	return false
}

// retractAlertKeyLocked invalidates exactly one wake and releases all targets that shared its receipt.
// A later send may have reassigned batch.wakeKey. w.mu is held.
func (w *agentSendWaitTracker) retractAlertKeyLocked(key agentSendWaitKey, batch *agentSendWaitBatch, wakeKey string, at time.Time, retracts *[]superviseSignal) {
	if wakeKey == "" {
		return
	}
	old := superviseSignal{Todo: key.TodoID, Kind: sigAgentSendReplies, To: key.Supervisor, Key: wakeKey}
	w.markRetractedLocked(old, at)
	*retracts = append(*retracts, old)
	for _, target := range batch.targets {
		if target.alertKey == wakeKey {
			target.alertKey = ""
		}
	}
	if batch.wakeKey == wakeKey {
		batch.wakeKey = ""
	}
}

// removeBatchTargetLocked retires ref and rebuilds wakes still owed to its siblings. w.mu is held.
func (w *agentSendWaitTracker) removeBatchTargetLocked(key agentSendWaitKey, batch *agentSendWaitBatch, ref SessionRef, at time.Time, retracts *[]superviseSignal, wakes *[]superviseSignal) {
	hadWake := batch.wakeKey != ""
	if target := batch.targets[ref]; target != nil {
		w.retractAlertKeyLocked(key, batch, target.alertKey, at, retracts)
	}
	delete(batch.targets, ref)
	w.retractAlertKeyLocked(key, batch, batch.wakeKey, at, retracts)
	if len(batch.targets) == 0 {
		delete(w.batches, key)
		if !hadWake {
			*retracts = append(*retracts, superviseSignal{Todo: key.TodoID, Kind: sigAgentSendReplies, To: key.Supervisor})
		}
		return
	}
	batch.epoch = w.nextEpochLocked()
	if g, ok := batch.completedSignal(key); ok {
		*wakes = append(*wakes, g)
	} else {
		*wakes = append(*wakes, batch.abnormalAlertSignalsLocked(key, w)...)
	}
}

// noteAgentSendReplyRead consumes settled or already-completed waits for ref when the sending
// conversation reads it back with agent_read, while leaving mid-turn peeks waiting.
func (s *Service) noteAgentSendReplyRead(self, machine string, sess proto.Session, items []proto.Item, readAt time.Time) {
	if self == "" || machine == "" || sess.SessionID == "" {
		return
	}
	ref := SessionRef{MachineID: machine, SessionID: sess.SessionID}
	w := &s.tasks.agentSendWaits
	var retracts, wakes []superviseSignal
	observed := false
	unsettledInBatch := false
	w.mu.Lock()
	wakes = append(wakes, w.pruneLocked(readAt)...)
	for key, batch := range w.batches {
		if key.Supervisor != self {
			continue
		}
		target := batch.targets[ref]
		if target == nil {
			continue
		}
		if !agentReadObservedReply(target, sess, items, readAt) {
			unsettledInBatch = true
			continue
		}
		observed = true
		w.removeBatchTargetLocked(key, batch, ref, readAt, &retracts, &wakes)
	}
	if observed || !unsettledInBatch {
		w.recordHandledLocked(self, ref, readAt)
	}
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	for _, g := range wakes {
		s.signal(g)
	}
	s.consumePendingAgentSendReplyTarget(self, ref, readAt, false, nil)
}

// dismissAgentSendReplyTarget retires any tracked wait or pending wake for (self, ref) after an
// explicit handling action (non-tracked agent_send, agent_interrupt, agent_archive).
func (s *Service) dismissAgentSendReplyTarget(self string, ref SessionRef, at time.Time) {
	if self == "" || ref.MachineID == "" || ref.SessionID == "" {
		return
	}
	w := &s.tasks.agentSendWaits
	var retracts, wakes []superviseSignal
	w.mu.Lock()
	wakes = append(wakes, w.pruneLocked(at)...)
	w.recordHandledLocked(self, ref, at)
	for key, batch := range w.batches {
		if key.Supervisor != self || batch.targets[ref] == nil {
			continue
		}
		w.removeBatchTargetLocked(key, batch, ref, at, &retracts, &wakes)
	}
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	for _, g := range wakes {
		s.signal(g)
	}
	s.consumePendingAgentSendReplyTarget(self, ref, at, false, nil)
}

// dismissAgentSendReplyWaitsForTodo retires reply waits and pending sigAgentSendReplies wakes for
// todoID. When self is empty (closed/deleted to-do), every supervisor's waits on todoID are retired. Agents that did not
// answer yet are still waited for, unless all says that no answer is wanted any more: nothing else may tell it.
func (s *Service) dismissAgentSendReplyWaitsForTodo(self, todoID string, all bool, at time.Time, agents ...TodoAgent) {
	if todoID == "" {
		return
	}
	w := &s.tasks.agentSendWaits
	var retracts, wakes []superviseSignal
	w.mu.Lock()
	wakes = append(wakes, w.pruneLocked(at)...)
	w.recordTodoHandledLocked(self, todoID, at)
	for key, batch := range w.batches {
		if key.TodoID == todoID && (self == "" || key.Supervisor == self) {
			for _, target := range batch.targets {
				if target.alertKey != "" {
					oldAlert := superviseSignal{Todo: todoID, Kind: sigAgentSendReplies, To: key.Supervisor, Key: target.alertKey, AgentSendAlert: true}
					w.markRetractedLocked(oldAlert, at)
					retracts = append(retracts, oldAlert)
				}
			}
			if batch.wakeKey != "" {
				old := superviseSignal{Todo: todoID, Kind: sigAgentSendReplies, To: key.Supervisor, Key: batch.wakeKey}
				w.markRetractedLocked(old, at)
				retracts = append(retracts, old)
			} else {
				retracts = append(retracts, superviseSignal{Todo: todoID, Kind: sigAgentSendReplies, To: key.Supervisor})
			}
			if all || !w.awaitAnswersLocked(batch) {
				delete(w.batches, key)
			}
			continue
		}
		if self != "" && key.Supervisor == self && key.TodoID == "" && len(agents) > 0 {
			for _, a := range agents {
				if a.ReleasedAt != nil || a.DismissedAt != nil {
					continue
				}
				ref := SessionRef{MachineID: a.MachineID, SessionID: a.SessionID}
				if target := batch.targets[ref]; target != nil && target.settled {
					w.recordHandledLocked(self, ref, at)
					w.removeBatchTargetLocked(key, batch, ref, at, &retracts, &wakes)
					if w.batches[key] == nil {
						break
					}
				}
			}
		}
	}
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	for _, g := range wakes {
		s.signal(g)
	}
	s.retractPendingAgentSendRepliesForTodo(self, todoID, false, at)
}

// markAgentSendReplyTodoDone records a to-do close under only the leaf agentSendWaits mutex so
// setTodoRow callers that still hold relays.mu (e.g. commitExpiredQuestionAnswer) cannot deadlock.
// todoRowSet flushes the durable SupervisePending retraction after releasing outer locks. What Agents answered stays to be
// told, and so does an answer that is still to come: only a review says that their supervisor dealt with it.
func (s *Service) markAgentSendReplyTodoDone(todoID string, at time.Time) {
	if todoID == "" {
		return
	}
	w := &s.tasks.agentSendWaits
	w.mu.Lock()
	for key, batch := range w.batches {
		if key.TodoID != todoID {
			continue
		}
		answers := batch.answersToTell()
		for _, target := range batch.targets {
			if target.alertKey != "" && (!answers || target.alertKey != batch.wakeKey) { // one signal can tell both
				w.markRetractedLocked(superviseSignal{Todo: todoID, Kind: sigAgentSendReplies, To: key.Supervisor, Key: target.alertKey, AgentSendAlert: true}, at)
			}
		}
		if answers {
			continue
		}
		if batch.wakeKey != "" {
			w.markRetractedLocked(superviseSignal{Todo: todoID, Kind: sigAgentSendReplies, To: key.Supervisor, Key: batch.wakeKey}, at)
		}
		delete(w.batches, key)
	}
	if w.pendingRetractTodos == nil {
		w.pendingRetractTodos = make(map[string]time.Time)
	}
	if prev, ok := w.pendingRetractTodos[todoID]; !ok || at.After(prev) {
		w.pendingRetractTodos[todoID] = at
	}
	w.mu.Unlock()
}

func (s *Service) flushPendingAgentSendReplyTodoRetractions() {
	w := &s.tasks.agentSendWaits
	w.mu.Lock()
	if len(w.pendingRetractTodos) == 0 {
		w.mu.Unlock()
		return
	}
	pending := w.pendingRetractTodos
	w.pendingRetractTodos = nil
	w.mu.Unlock()
	for todoID, at := range pending {
		s.retractPendingAgentSendRepliesForTodo("", todoID, true, at)
	}
}

// noteAgentSendInteractionAnswered retracts a pending needs_you wake for (self, machine, sessionID)
// and resets an active tracked target to wait for the post-answer reply.
func (s *Service) noteAgentSendInteractionAnswered(self, machine, sessionID string, sess proto.Session, at time.Time) {
	if self == "" || machine == "" || sessionID == "" {
		return
	}
	ref := SessionRef{MachineID: machine, SessionID: sessionID}
	w := &s.tasks.agentSendWaits
	var retracts, flushed []superviseSignal
	activeInBatch := false
	w.mu.Lock()
	flushed = w.pruneLocked(at)
	for key, batch := range w.batches {
		if key.Supervisor != self {
			continue
		}
		target := batch.targets[ref]
		if target == nil {
			continue
		}
		if target.settled && target.outcome == "needs_you" {
			activeInBatch = true
			hadWake := batch.wakeKey != ""
			w.retractAlertKeyLocked(key, batch, target.alertKey, at, &retracts)
			w.retractAlertKeyLocked(key, batch, batch.wakeKey, at, &retracts)
			if !hadWake {
				retracts = append(retracts, superviseSignal{Todo: key.TodoID, Kind: sigAgentSendReplies, To: self})
			}
			target.unverifiedAt = time.Time{}
			target.settled, target.outcome, target.settledAt = false, "", time.Time{}
			target.sawWorking = false
			target.sentAt, target.inputID = at, ""
			target.baselineRev, target.baselineUpdatedAt = sess.Rev, sess.UpdatedAt
			batch.epoch = w.nextEpochLocked()
			if at.After(batch.lastSentAt) {
				batch.lastSentAt = at
			}
			if at.After(batch.lastActivityAt) {
				batch.lastActivityAt = at
			}
			flushed = append(flushed, batch.abnormalAlertSignalsLocked(key, w)...)
		} else if !target.settled {
			activeInBatch = true
		}
	}
	if !activeInBatch {
		w.recordHandledLocked(self, ref, at)
	}
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	for _, g := range flushed {
		s.signal(g)
	}
	if !activeInBatch {
		s.consumePendingAgentSendReplyTarget(self, ref, at, true, nil)
	}
}

func parseAgentSendDetailRefs(detail string) []SessionRef {
	if strings.TrimSpace(detail) == "" {
		return nil
	}
	var refs []SessionRef
	for _, part := range strings.Split(detail, "; ") {
		idx := strings.LastIndex(part, " (")
		if idx < 0 {
			continue
		}
		rest := part[idx+2:]
		end := strings.Index(rest, "):")
		if end <= 0 {
			continue
		}
		mid, sid, ok := strings.Cut(rest[:end], "/")
		if ok && mid != "" && sid != "" {
			refs = append(refs, SessionRef{MachineID: mid, SessionID: sid})
		}
	}
	return refs
}

func narrowAgentSendSignal(g superviseSignal, ref SessionRef, at time.Time, onlyNeedsYou bool, asked *agentSendWaitTarget, nextEpoch func() uint64) (superviseSignal, bool, bool) {
	if len(g.AgentSendTargets) > 0 {
		remaining := make([]agentSendWakeTarget, 0, len(g.AgentSendTargets))
		removed := false
		for _, t := range g.AgentSendTargets {
			if t.MachineID == ref.MachineID && t.SessionID == ref.SessionID &&
				(!onlyNeedsYou || t.Outcome == "needs_you") &&
				(asked != nil && asked.supersedes(t) || asked == nil && (t.SettledAt.IsZero() || !t.SettledAt.After(at))) {
				removed = true
				continue
			}
			remaining = append(remaining, t)
		}
		if !removed {
			return superviseSignal{}, false, false
		}
		if len(remaining) == 0 {
			return superviseSignal{}, true, true
		}
		detail, incomplete, latestAt, sorted := formatAgentSendTargets(remaining)
		narrowed := g
		narrowed.Key = fmt.Sprintf("%s~%d", g.Key, nextEpoch())
		narrowed.Detail = detail
		narrowed.AgentSendIncomplete = incomplete
		narrowed.AgentSendTargets = sorted
		narrowed.PendingPredecessors = nil
		if asked != nil && g.BatchWindow == nil {
			narrowed.BatchWindow = g.gatherWindow() // what is left keeps the deadline it shared, after a restart too
		}
		if !latestAt.IsZero() {
			narrowed.At = latestAt
		}
		return narrowed, true, false
	}
	if !g.At.IsZero() && g.At.After(at) {
		return superviseSignal{}, false, false
	}
	needle := fmt.Sprintf("(%s/%s):", ref.MachineID, ref.SessionID)
	parts := strings.Split(g.Detail, "; ")
	remaining := make([]string, 0, len(parts))
	removed := false
	for _, part := range parts {
		if strings.Contains(part, needle) && (!onlyNeedsYou || strings.HasSuffix(strings.TrimSpace(part), ": needs_you")) {
			removed = true
			continue
		}
		if strings.TrimSpace(part) != "" {
			remaining = append(remaining, part)
		}
	}
	if !removed {
		return superviseSignal{}, false, false
	}
	if len(remaining) == 0 {
		return superviseSignal{}, true, true
	}
	narrowed := g
	narrowed.Key = fmt.Sprintf("%s~%d", g.Key, nextEpoch())
	narrowed.Detail = strings.Join(remaining, "; ")
	narrowed.AgentSendIncomplete = false
	for _, part := range remaining {
		if !strings.HasSuffix(strings.TrimSpace(part), ": replied") {
			narrowed.AgentSendIncomplete = true
			break
		}
	}
	narrowed.PendingPredecessors = nil
	return narrowed, true, false
}

func clearEmptyBatchBucketLocked(b *superviseBook, to string) {
	if to == "" {
		return
	}
	for _, other := range b.pending {
		if other.batchTo == to {
			return
		}
	}
	delete(b.batch, to)
}

// consumePendingAgentSendReplyTarget narrows or retracts restored pending/durable sigAgentSendReplies
// entries for self when ref is read or handled after a restart (when w.batches has no live batch), or was sent asked:
// that supersedes its answers by the send they belong to, and abnormal events stay.
func (s *Service) consumePendingAgentSendReplyTarget(self string, ref SessionRef, at time.Time, onlyNeedsYou bool, asked *agentSendWaitTarget) {
	b := &s.supervise
	w := &s.tasks.agentSendWaits
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()

	liveOwned := func(g superviseSignal) bool {
		if asked != nil && isAgentSendAlertSignal(g) {
			return true
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		batch := w.batches[agentSendWaitKey{Supervisor: g.To, TodoID: g.Todo}]
		if batch == nil {
			return false
		}
		if isAgentSendAlertSignal(g) {
			return batch.hasAlertKey(g.Key)
		}
		return batch.wakeKey != "" && batch.wakeKey == g.Key
	}
	markAndNext := func(old superviseSignal) func() uint64 {
		return func() uint64 {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.markRetractedLocked(old, at)
			return w.nextEpochLocked()
		}
	}
	markRetracted := func(old superviseSignal) {
		w.mu.Lock()
		w.markRetractedLocked(old, at)
		w.mu.Unlock()
	}

	type narrowedEntry struct {
		oldKey string
		rep    superviseSignal
	}
	narrowedByID := map[string]narrowedEntry{}
	deletedByID := map[string]superviseSignal{}
	for id, cur := range b.pending {
		if cur.Kind != sigAgentSendReplies || cur.To != self || liveOwned(cur) {
			continue
		}
		narrowed, changed, drop := narrowAgentSendSignal(cur, ref, at, onlyNeedsYou, asked, markAndNext(cur))
		if !changed {
			continue
		}
		markRetracted(cur)
		b.forgetToldLocked(cur)
		if drop {
			delete(b.pending, id)
			clearEmptyBatchBucketLocked(b, cur.batchTo)
			deletedByID[id] = cur
		} else {
			b.pending[id] = narrowed
			narrowedByID[id] = narrowedEntry{oldKey: cur.Key, rep: narrowed}
		}
	}

	r := &s.relays
	r.mu.Lock()
	if s.relayLocked(context.Background()) && len(r.st.SupervisePending) > 0 {
		previous := maps.Clone(r.st.SupervisePending)
		next := maps.Clone(previous)
		dirty := false
		for id, cur := range next {
			if cur.Kind != sigAgentSendReplies || cur.To != self || liveOwned(cur) {
				continue
			}
			if entry, ok := narrowedByID[id]; ok && cur.Key == entry.oldKey {
				next[id] = entry.rep
				dirty = true
				continue
			}
			if del, ok := deletedByID[id]; ok && cur.Key == del.Key {
				delete(next, id)
				dirty = true
				continue
			}
			narrowed, changed, drop := narrowAgentSendSignal(cur, ref, at, onlyNeedsYou, asked, markAndNext(cur))
			if !changed {
				continue
			}
			markRetracted(cur)
			b.forgetToldLocked(cur)
			if drop {
				delete(next, id)
			} else {
				next[id] = narrowed
			}
			dirty = true
		}
		if dirty {
			if len(next) == 0 {
				next = nil
			}
			r.st.SupervisePending = next
			if err := s.saveRelayLocked(); err != nil {
				r.st.SupervisePending = previous
				s.logf("supervise: could not update pending agent_send_replies after read: %v", err)
			}
		}
	}
	r.mu.Unlock()
}

// retractPendingAgentSendRepliesForTodo withdraws what waits to be told of todoID's Agents up to at; answered keeps what they
// answered: a close is no reason not to tell it.
func (s *Service) retractPendingAgentSendRepliesForTodo(self, todoID string, answered bool, at time.Time) {
	prefix := todoID + "|" + sigAgentSendReplies + "@"
	matches := func(id string, g superviseSignal) bool {
		if g.Kind != sigAgentSendReplies || g.Todo != todoID || !strings.HasPrefix(id, prefix) {
			return false
		}
		return (self == "" || g.To == self) && !g.At.After(at) && !(answered && g.answersAfter(at))
	}
	b := &s.supervise
	w := &s.tasks.agentSendWaits
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	var retracted []superviseSignal
	for id, cur := range b.pending {
		if !matches(id, cur) {
			continue
		}
		delete(b.pending, id)
		clearEmptyBatchBucketLocked(b, cur.batchTo)
		b.forgetToldLocked(cur)
		retracted = append(retracted, cur)
	}
	r := &s.relays
	r.mu.Lock()
	if s.relayLocked(context.Background()) && len(r.st.SupervisePending) > 0 {
		previous := maps.Clone(r.st.SupervisePending)
		next := maps.Clone(previous)
		dirty := false
		for id, cur := range next {
			if !matches(id, cur) {
				continue
			}
			delete(next, id)
			b.forgetToldLocked(cur)
			retracted = append(retracted, cur)
			dirty = true
		}
		if dirty {
			if len(next) == 0 {
				next = nil
			}
			r.st.SupervisePending = next
			if err := s.saveRelayLocked(); err != nil {
				r.st.SupervisePending = previous
				s.logf("supervise: could not retract pending agent_send_replies for %s: %v", todoID, err)
			}
		}
	}
	r.mu.Unlock()
	if len(retracted) > 0 {
		w.mu.Lock()
		for _, g := range retracted {
			w.markRetractedLocked(g, at)
		}
		w.mu.Unlock()
	}
}

func (b *agentSendWaitBatch) hasAlertKey(key string) bool {
	if b == nil || key == "" {
		return false
	}
	for _, target := range b.targets {
		if target.alertKey == key {
			return true
		}
	}
	return false
}

// The generation check covers an observation or digest retry racing with a later send's retraction,
// as well as restored or long-deferred durable outbox wakes whose in-memory batch has already expired.
func (s *Service) agentSendReplyWakeCurrent(g superviseSignal) bool {
	if g.Kind != sigAgentSendReplies {
		return true
	}
	keeps, w := s.keepsAnswers(g), &s.tasks.agentSendWaits
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.isRetractedLocked(g) {
		return false
	}
	if batch := w.batches[agentSendWaitKey{Supervisor: g.To, TodoID: g.Todo}]; batch != nil && !isAgentSendAlertSignal(g) {
		if !strings.HasPrefix(g.Key, "timeout:") && (!keeps || !batch.supervised || batch.wakeKey == g.Key) {
			return batch.wakeKey != "" && batch.wakeKey == g.Key
		}
	}
	if w.isTodoHandledLocked(g) {
		return false
	}
	if len(g.AgentSendTargets) > 0 {
		unread := w.unreadTargetsLocked(g.To, g.At, w.lastRoundLocked(g, keeps))
		if g.AgentSendSupervised && !isAgentSendAlertSignal(g) && len(w.turnCovered) > 0 {
			filtered := make([]agentSendWakeTarget, 0, len(unread))
			for _, t := range unread {
				canon := SessionRef{MachineID: s.canonical(t.MachineID), SessionID: t.SessionID}
				if t.Outcome == "replied" && w.isTargetTurnCoveredLocked(g.To, g.Todo, canon, t.InputID, t.SentAt) {
					continue
				}
				filtered = append(filtered, t)
			}
			unread = filtered
		}
		return len(unread) > 0
	}
	if refs := parseAgentSendDetailRefs(g.Detail); len(refs) > 0 && w.allRefsHandledLocked(g.To, g.At, refs) {
		return false
	}
	return true
}

// agentSendReplyStillValid revalidates a sigAgentSendReplies signal before rendering or retrying a
// tried queued relay. Untried restored or long-deferred wakes can narrow to only remaining unread/uncovered targets;
// tried queued relays keep their exact text while unread targets remain and drop once all are handled.
func (s *Service) agentSendReplyStillValid(g superviseSignal, triedQueued bool) (superviseSignal, bool) {
	if g.Kind != sigAgentSendReplies {
		return g, true
	}
	keeps, w := !triedQueued && s.keepsAnswers(g), &s.tasks.agentSendWaits
	w.mu.Lock()
	defer w.mu.Unlock()
	if !triedQueued {
		if w.isRetractedLocked(g) {
			return superviseSignal{}, false
		}
		if batch := w.batches[agentSendWaitKey{Supervisor: g.To, TodoID: g.Todo}]; batch != nil && !isAgentSendAlertSignal(g) {
			if !strings.HasPrefix(g.Key, "timeout:") && (!keeps || !batch.supervised) {
				if batch.wakeKey == "" || batch.wakeKey != g.Key {
					return superviseSignal{}, false
				}
			}
		}
	}
	if w.isTodoHandledLocked(g) {
		return superviseSignal{}, false
	}
	if len(g.AgentSendTargets) > 0 {
		unread := w.unreadTargetsLocked(g.To, g.At, w.lastRoundLocked(g, keeps))
		if !triedQueued && g.AgentSendSupervised && !isAgentSendAlertSignal(g) && len(w.turnCovered) > 0 {
			filtered := make([]agentSendWakeTarget, 0, len(unread))
			for _, t := range unread {
				canon := SessionRef{MachineID: s.canonical(t.MachineID), SessionID: t.SessionID}
				if t.Outcome == "replied" && w.isTargetTurnCoveredLocked(g.To, g.Todo, canon, t.InputID, t.SentAt) {
					continue
				}
				filtered = append(filtered, t)
			}
			unread = filtered
		}
		if len(unread) == 0 {
			return superviseSignal{}, false
		}
		if !triedQueued && len(unread) < len(g.AgentSendTargets) {
			detail, incomplete, latestAt, sorted := formatAgentSendTargets(unread)
			g.Detail = detail
			g.AgentSendIncomplete = incomplete
			g.AgentSendTargets = sorted
			if !latestAt.IsZero() {
				g.At = latestAt
			}
		}
		return g, true
	}
	if refs := parseAgentSendDetailRefs(g.Detail); len(refs) > 0 && w.allRefsHandledLocked(g.To, g.At, refs) {
		return superviseSignal{}, false
	}
	return g, true
}

func (s *Service) retireAgentSendReplyWakes(list []superviseSignal) {
	w := &s.tasks.agentSendWaits
	now := time.Now()
	var wakes []superviseSignal
	w.mu.Lock()
	for _, g := range list {
		if g.Kind != sigAgentSendReplies {
			continue
		}
		key := agentSendWaitKey{Supervisor: g.To, TodoID: g.Todo}
		w.markRetractedLocked(g, now)
		batch := w.batches[key]
		if batch == nil {
			continue
		}
		if isAgentSendAlertSignal(g) {
			removed := false
			for ref, target := range batch.targets {
				if target.alertKey == g.Key {
					delete(batch.targets, ref)
					removed = true
				}
			}
			if !removed {
				continue
			}
			if len(batch.targets) == 0 {
				delete(w.batches, key)
				continue
			}
			if next, ok := batch.completedSignal(key); ok {
				wakes = append(wakes, next)
			}
			continue
		}
		if batch.wakeKey == g.Key {
			// Keep any targets still holding an undelivered standalone alert; otherwise drop the batch.
			for ref, target := range batch.targets {
				if target.alertKey == "" {
					delete(batch.targets, ref)
				}
			}
			batch.wakeKey = ""
			if len(batch.targets) == 0 {
				delete(w.batches, key)
			}
		}
	}
	w.mu.Unlock()
	for _, g := range wakes {
		s.signal(g)
	}
}

// retireDeliveredAgentSendReplyWakes retires delivered targets even when a concurrent follow-up
// agent_send expanded the batch while tryDirectRelay was in flight.
func (s *Service) retireDeliveredAgentSendReplyWakes(list []superviseSignal) {
	w := &s.tasks.agentSendWaits
	now := time.Now()
	var retracts, wakes []superviseSignal
	w.mu.Lock()
	for _, g := range list {
		if g.Kind != sigAgentSendReplies {
			continue
		}
		w.markRetractedLocked(g, now)
		key := agentSendWaitKey{Supervisor: g.To, TodoID: g.Todo}
		batch := w.batches[key]
		if batch == nil {
			continue
		}
		if isAgentSendAlertSignal(g) {
			removed := false
			for ref, target := range batch.targets {
				if target.alertKey == g.Key {
					delete(batch.targets, ref)
					removed = true
				}
			}
			if !removed {
				for _, dt := range g.AgentSendTargets {
					ref := SessionRef{MachineID: dt.MachineID, SessionID: dt.SessionID}
					if cur := batch.targets[ref]; cur != nil && cur.settled && (dt.SentAt.IsZero() || !cur.sentAt.After(dt.SentAt)) {
						delete(batch.targets, ref)
						removed = true
					}
				}
			}
			if !removed {
				continue
			}
			if len(batch.targets) == 0 {
				delete(w.batches, key)
				continue
			}
			if next, ok := batch.completedSignal(key); ok {
				wakes = append(wakes, next)
			}
			continue
		}
		if batch.wakeKey == g.Key {
			for ref, target := range batch.targets {
				if target.alertKey == "" {
					delete(batch.targets, ref)
				}
			}
			batch.wakeKey = ""
			if len(batch.targets) == 0 {
				delete(w.batches, key)
			}
			continue
		}
		removed := false
		for _, dt := range g.AgentSendTargets {
			ref := SessionRef{MachineID: dt.MachineID, SessionID: dt.SessionID}
			if cur := batch.targets[ref]; cur != nil && cur.settled && cur.alertKey == "" && (dt.SentAt.IsZero() || !cur.sentAt.After(dt.SentAt)) {
				delete(batch.targets, ref)
				removed = true
			}
		}
		if !removed {
			continue
		}
		oldWakeKey := batch.wakeKey
		if oldWakeKey != "" {
			old := superviseSignal{Todo: key.TodoID, Kind: sigAgentSendReplies, To: key.Supervisor, Key: oldWakeKey}
			w.markRetractedLocked(old, now)
			retracts = append(retracts, old)
		}
		if len(batch.targets) == 0 {
			delete(w.batches, key)
			continue
		}
		batch.epoch, batch.wakeKey = w.nextEpochLocked(), ""
		if next, ok := batch.completedSignal(key); ok {
			wakes = append(wakes, next)
		}
	}
	w.mu.Unlock()
	for _, g := range retracts {
		s.retractSuperviseSignal(g)
	}
	for _, g := range wakes {
		s.signal(g)
	}
}

func (s *Service) retargetAgentSendWaits(oldSupervisor, newSupervisor string, todoIDs map[string]bool) {
	if oldSupervisor == "" || newSupervisor == "" || oldSupervisor == newSupervisor || len(todoIDs) == 0 {
		return
	}
	w := &s.tasks.agentSendWaits
	w.mu.Lock()
	defer w.mu.Unlock()
	for todoID := range todoIDs {
		oldKey, newKey := agentSendWaitKey{oldSupervisor, todoID}, agentSendWaitKey{newSupervisor, todoID}
		if batch, ok := w.batches[oldKey]; ok {
			delete(w.batches, oldKey)
			if existing := w.batches[newKey]; existing != nil {
				if existing.targets == nil {
					existing.targets = map[SessionRef]*agentSendWaitTarget{}
				}
				for ref, target := range batch.targets {
					if _, has := existing.targets[ref]; !has {
						existing.targets[ref] = target
					}
				}
				existing.supervised = existing.supervised || batch.supervised
				if batch.lastActivityAt.After(existing.lastActivityAt) {
					existing.lastActivityAt = batch.lastActivityAt
				}
			} else {
				w.batches[newKey] = batch
			}
		}
		if at, ok := w.todoHandledAt[oldKey]; ok {
			delete(w.todoHandledAt, oldKey)
			if at.After(w.todoHandledAt[newKey]) {
				if w.todoHandledAt == nil {
					w.todoHandledAt = map[agentSendWaitKey]time.Time{}
				}
				w.todoHandledAt[newKey] = at
			}
		}
	}
	for covKey, at := range w.turnCovered {
		if covKey.Supervisor == oldSupervisor && todoIDs[covKey.TodoID] {
			delete(w.turnCovered, covKey)
			nextKey := agentSendTurnCoveredKey{Supervisor: newSupervisor, TodoID: covKey.TodoID, Ref: covKey.Ref, InputID: covKey.InputID}
			if at.After(w.turnCovered[nextKey]) {
				w.turnCovered[nextKey] = at
			}
		}
	}
}

// answerWaits reports whether g, what Agents of a to-do answered their supervisor, must not make a letter by itself now
// because each of them works on, or news that it stopped takes the answer along (agentwait.AnswerWaits). It is enough for one
// of them that nothing else will tell its answer.
func (s *Service) answerWaits(ctx context.Context, g superviseSignal, now time.Time) bool {
	t, ok := s.todoNow(g.Todo)
	if !g.plainReply() || len(g.AgentSendTargets) == 0 || !ok || t.DoneAt != nil || t.Supervision == nil ||
		s.effectiveSupervisor(ctx, s.settings(ctx), t) != g.To || !s.supervisionAllowed(ctx, superviseSignal{Todo: t.ID, Kind: sigIdle}) {
		return false
	}
	seen := s.answerersOf(ctx, []superviseSignal{g})
	if !seen.todos[t.ID] {
		return true // it came after the round began: the next one looks at its Agents
	}
	agents, reached := seen.agents(t, s.canonical)
	if !reached {
		return false
	}
	agents = s.withPersonWait(agents)
	agents = currentTaskAgents(agents, supersededAgents(t, agents))
	turn, known := s.turnOf(ctx, t.ID)
	news := known && turn.Signal != nil && turn.Signal.Told == nil || t.Supervision.AutoReviewRunning || s.stopNewsPending(t.ID)
	batch := s.supervisionDigestPolicy(ctx).Batch
	due := batch > 0 && !g.batchAnchor(now).Add(batch).After(now.Add(time.Second))
	return !slices.ContainsFunc(g.AgentSendTargets, func(a agentSendWakeTarget) bool {
		i := slices.IndexFunc(agents, func(c proto.Session) bool {
			return c.SessionID == a.SessionID && s.canonical(c.MachineID) == s.canonical(a.MachineID)
		})
		if i < 0 || agentSendNeedsYou(&agents[i]) {
			return true
		}
		judged := known && turn.Session == a.SessionID && (turn.State != turnDone || turn.Judged != nil) &&
			(slices.Contains(turn.InputIDs, a.InputID) || !turn.At.Before(a.SettledAt))
		return !taskapp.SessionActiveWork(agents[i]) && !taskapp.SessionPendingWorkVeto(agents[i]) &&
			!agentwait.AnswerWaits(agents[i], a.SettledAt, now, due, news, judged)
	})
}

// stopNewsPending reports whether the news that todo's Agents stopped, or finished, waits to be told.
func (s *Service) stopNewsPending(todo string) bool {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, g := range b.pending {
		if g.Todo == todo && (g.finishNews() || turnSignalKind(g) || g.Kind == sigAllStopped) {
			return true
		}
	}
	return false
}

// holdEarly takes out of groups, by recipient, the answers that wait (answerWaits) and the reminders of a review whose time is
// not over (reviewTooEarly). They stay pending and move nobody's deadline; each is looked at again when its hold ends. An answer
// goes with the next letter to that recipient, whenever that is.
func (s *Service) holdEarly(ctx context.Context, now, prev time.Time, groups ...map[string][]superviseSignal) {
	onWay := s.finishNewsOnWay(ctx)
	var held []superviseSignal
	waits := map[string]bool{} // the recipients of held
	for _, group := range groups {
		for to, list := range group {
			kept := list[:0]
			for _, g := range list {
				if g.loneFor = ""; s.answerWaits(ctx, g, now) {
					held, waits[to] = append(held, g.heldAnswer(to, now)), true
				} else if s.reviewTooEarly(ctx, g, now, onWay) {
					held, waits[to] = append(held, g.heldAnswer("", now)), true
				} else {
					kept = append(kept, g)
				}
			}
			group[to] = kept
		}
	}
	if len(held) == 0 {
		return
	}
	s.restoreDigest(held, time.Time{}, prev)
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	for to := range waits { // the time it was due is no deadline for the others
		b.recomputeBatchEarliestLocked(to)
	}
}

func (g superviseSignal) heldAnswer(to string, now time.Time) superviseSignal {
	g.hold, g.loneFor = g.hold.Defer(now, time.Time{}, ""), to
	g.batchTo, g.batchUntil, g.batchCooling, g.BatchWindow, g.BorrowedWindow = "", time.Time{}, false, nil, nil
	return g
}

// answersAfter reports whether g still has something to tell after its to-do was closed at done: what an Agent answered, whenever
// that was, or that it came to wait for somebody since. One that went away with the to-do is no news.
func (g superviseSignal) answersAfter(done time.Time) bool {
	return g.Kind == sigAgentSendReplies && slices.ContainsFunc(g.AgentSendTargets, func(a agentSendWakeTarget) bool {
		return a.Outcome == "replied" || a.Outcome == "needs_you" && a.SettledAt.After(done)
	})
}

// answersToTell reports whether an Agent of batch answered, or still may: a close that its supervisor did not judge leaves that.
func (batch *agentSendWaitBatch) answersToTell() bool {
	for _, t := range batch.targets {
		if !t.settled || t.outcome == "replied" {
			return true
		}
	}
	return false
}

// awaitAnswersLocked leaves in batch only the Agents that did not answer yet, for a to-do whose supervisor dealt with the
// others; ok is false when there are none. w.mu is held.
func (w *agentSendWaitTracker) awaitAnswersLocked(batch *agentSendWaitBatch) (ok bool) {
	maps.DeleteFunc(batch.targets, func(_ SessionRef, t *agentSendWaitTarget) bool { return t.settled })
	batch.wakeKey, batch.epoch = "", w.nextEpochLocked()
	return len(batch.targets) > 0
}

// answerers is how the computers show the Agents whose answers wait to be told. A round of supervision reads it once, before it
// takes a lock: a computer that hangs must not hold up what other conversations are to be told.
type answerers struct {
	todos map[string]bool            // whose Agents were looked for
	lists map[string][]proto.Session // by computer that answered
	words map[string]agentSendAnswer // by the input they answer, for an answer that was kept without its words
}

type answerersKey struct{}

// withAnswerers is ctx for a round of supervision that begins now, with what it needs to know of the Agents that answered.
func (s *Service) withAnswerers(ctx context.Context) context.Context {
	enabled, now := s.supervisionDigestPolicy(ctx).Enabled, time.Now()
	b := &s.supervise
	b.mu.Lock()
	list := slices.DeleteFunc(slices.Collect(maps.Values(b.pending)), func(g superviseSignal) bool {
		return (signalNotBeforePending(g, now) || supervisionBatchDeferred(g, now, enabled)) && !slices.ContainsFunc(g.AgentSendTargets, agentSendWakeTarget.lacksWords)
	})
	b.mu.Unlock()
	return context.WithValue(ctx, answerersKey{}, s.seeAnswerers(ctx, list))
}

// answerersOf is what the round of ctx knows, or, outside of one, what the computers show now of the Agents in list.
func (s *Service) answerersOf(ctx context.Context, list []superviseSignal) *answerers {
	if seen, ok := ctx.Value(answerersKey{}).(*answerers); ok {
		return seen
	}
	return s.seeAnswerers(ctx, list)
}

// seeAnswerers asks each computer once, all of them at the same time and no longer than one may take.
func (s *Service) seeAnswerers(ctx context.Context, list []superviseSignal) *answerers {
	seen := &answerers{todos: map[string]bool{}, lists: map[string][]proto.Session{}, words: map[string]agentSendAnswer{}}
	asked := map[string][]agentSendWakeTarget{} // by computer: the answers there that lack their words
	for _, g := range list {
		if g.Kind != sigAgentSendReplies {
			continue
		}
		for _, a := range g.AgentSendTargets {
			if a.lacksWords() {
				machine := s.canonical(a.MachineID)
				asked[machine] = append(asked[machine], a)
			}
		}
		if t, ok := s.todoNow(g.Todo); ok && g.plainReply() {
			seen.todos[t.ID] = true
			for _, a := range t.Agents {
				if machine := s.canonical(a.MachineID); a.ReleasedAt == nil && a.DismissedAt == nil && asked[machine] == nil {
					asked[machine] = []agentSendWakeTarget{}
				}
			}
		}
	}
	_, _, most := s.reachBounds()
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for machine, targets := range asked {
		wg.Go(func() {
			list, ok, _ := s.sessionsReachedState(ctx, machine)
			if !ok {
				return
			}
			words := map[string]agentSendAnswer{}
			for _, a := range targets {
				if c, ok := findListedSession(list, a.SessionID); ok {
					maps.Copy(words, completedAgentSendInputs(c, s.agentSendProofItems(ctx, machine, a.SessionID)))
				}
			}
			mu.Lock()
			defer mu.Unlock()
			seen.lists[machine] = list
			maps.Copy(seen.words, words)
		})
	}
	wg.Wait()
	return seen
}

// agents is t's Agents as their computers list them; reached is false when one of the computers did not answer.
func (seen *answerers) agents(t Todo, canonical func(string) string) (agents []proto.Session, reached bool) {
	for _, a := range t.Agents {
		if a.ReleasedAt != nil || a.DismissedAt != nil {
			continue
		}
		list, ok := seen.lists[canonical(a.MachineID)]
		if !ok {
			return nil, false
		}
		if c, ok := findListedSession(list, a.SessionID); ok {
			agents = append(agents, c)
		}
	}
	return agents, true
}

// lacksWords reports whether a is an answer kept without what it says: by an older version, or given on a card.
func (a agentSendWakeTarget) lacksWords() bool {
	return a.Outcome == "replied" && a.Answer.Text == "" && a.InputID != ""
}

// answersText is what the Agents of g answered, and whether some of it is left out. An answer without its words is looked for
// in the turn that it ended, never in a later one.
func (s *Service) answersText(ctx context.Context, g superviseSignal) (text string, cut bool) {
	var parts []string
	for _, a := range g.AgentSendTargets {
		answer := a.Answer
		if a.Outcome != "replied" {
			continue
		}
		if a.lacksWords() {
			answer = s.answerersOf(ctx, []superviseSignal{g}).words[a.InputID]
		}
		if answer.Text == "" {
			cut = true
			continue
		}
		part := prompts.ContextBody(answer.Text)
		if len(g.AgentSendTargets) > 1 {
			part = prompts.ContextBody(clip(oneLine(a.Label), 80)) + ":\n" + part
		}
		parts, cut = append(parts, part), cut || answer.Cut
	}
	return strings.Join(parts, "\n\n"), cut && len(parts) > 0
}
