package tray

import (
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// row is one row of an entry: a task, an Agent opened by hand, a plan waiting for Start or a message card waiting for
// Send (lib/assistant-entries.ts NeedsYouItem, RunningItem, FinishedItem).
type row struct {
	key     string
	task    *todo          // a task's to-do (its park card dropped when the card is homed elsewhere)
	session *proto.Session // an Agent's session
	status  string
	asks    []*proto.Interaction
	// countsOpen: the To-dos page counts the task open; activity: one of its Agents has background work.
	countsOpen, activity bool
	// rank and at order the row in its entry: its status's rank and its slot's anchor.
	rank int
	at   time.Time
	// steps are the waiting steps a Needs you row carries; stays: it waits for more than its asks.
	steps []*row
	stays bool
	// fresh and ended: a Finished row nobody has opened since it finished, and when it finished (ms).
	fresh bool
	ended int64
	// firstAsk is when the row's first card was asked, for Needs you's order.
	firstAsk time.Time
	// createdAt is a plan's, for Needs you's order of plans.
	createdAt time.Time
}

// entries are a conversation's entries, each in its order (lib/assistant-entries.ts AssistantEntries).
type entries struct {
	needsYou, verify, running, shelved, backlog, parked, review, finished []*row
	// runningRoots is each active running task's top-level In progress row, by to-do id.
	runningRoots map[wireids.TodoID]wireids.TodoID
	// backlogRoots is each folded backlog task's top-level row, by to-do id.
	backlogRoots map[wireids.TodoID]wireids.TodoID
	runningCount int
	backlogCount int
}

// waitsOnYou: task states that wait on the user, an asking Agent or a turn broken off on an error.
func waitsOnYou(status string) bool { return status == statusNeedsYou || status == statusInterrupted }

// withNeeds is a task's status when some of its Agents ask under another task (own: its status from its own Agents
// alone): it does not wait on the user for them.
func withNeeds(all, own string) string {
	if all == statusNeedsYou && own != statusNeedsYou {
		if own == statusNotStarted {
			return statusWorking
		}
		return own
	}
	return all
}

// entryStatus is a task's status, failed too when only its plan says the start failed (a hub from before #1077).
func (b *book) entryStatus(t *todo, plans map[string]assistantwire.TrayPlan) string {
	st := b.status(t)
	if st == statusNotStarted && startFailure(t, plans) {
		return statusFailed
	}
	return st
}

// openSupervisorNeedsUser says an open task's supervisor escalated to needs_user and its round is not dismissed.
func openSupervisorNeedsUser(t *todo) bool {
	return t.DoneAt.IsZero() && reviewState(t) == reviewNeedsUser && !decisionHidden(t)
}

// lookDuringReview says the task asks the owner to look at its result while its supervisor still reviews it.
func lookDuringReview(t *todo) bool {
	a := openAsk(t)
	return t.DoneAt.IsZero() && a != nil && a.Outcome == "" && reviewState(t) == reviewPending && !decisionHidden(t)
}

// viewNeedsYou says the manager's view puts the to-do in Needs you. A look asked for during a review is there whatever the
// view says: only a to-do with a stored state has it in its view, as the leader reports read the view of one without
// and must not take the look for a stall.
func viewNeedsYou(t *todo) bool {
	return t.View != nil && (t.View.Section == assistantwire.TodoListSectionNeedsYou || lookDuringReview(t))
}

// ownersOwn says something of the to-do is explicitly the owner's to do, so that a quiet task shows it too: a delivery
// held for their approval, a look asked for during a review, a check handed to them, or a decision its supervisor passed
// on. A question of a quiet task's Agent is not: it is the supervisor's until passed on (mainAsks).
func ownersOwn(t *todo) bool {
	d := heldDelivery(t)
	return d != nil && d.Unblock == "user" || lookDuringReview(t) || reviewState(t) == reviewUserCheck || openSupervisorNeedsUser(t)
}

// taskAwaitsDecision says the task waits for the owner's decision: an open task's ask, or its supervisor's
// needs_user; never a finished task (lib/assistant-entries.ts taskAwaitsDecision).
func taskAwaitsDecision(t *todo) bool {
	if !t.DoneAt.IsZero() {
		return false
	}
	ask := openAsk(t)
	review := reviewState(t)
	if review == reviewUserCheck {
		return ask != nil && (len(ask.Questions) > 0 || ask.Outcome == "decide" || ask.Outcome == "cannot")
	}
	return ask != nil || review == reviewNeedsUser
}

// underReview says the task waits for its supervisor's review with nothing of it running.
func underReview(t *todo, status string) bool {
	if heldForSupervisor(t) && atRest(status) {
		return true
	}
	return t.DoneAt.IsZero() && reviewState(t) == reviewPending && awaitsReview(t, status)
}

// unmetPrerequisites are the open to-dos blocking t (lib/assistant-entries.ts unmetPrerequisiteIds).
func unmetPrerequisites(t *todo, byID map[wireids.TodoID]*todo) []string {
	if closed(t) {
		return nil
	}
	strict := t.PrerequisiteBlockers != nil
	raw := t.PrerequisiteBlockers
	if !strict {
		raw = t.After
	}
	var ids []string
	seen := map[string]bool{}
	for _, r := range raw {
		id := strings.TrimSpace(r)
		if id == "" || seen[id] {
			continue
		}
		if dep := byID[wireids.TodoID(id)]; dep != nil {
			if closed(dep) {
				continue
			}
		} else if !strict {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// notStartedTask says an In progress task row is one nobody started: listed, never counted
// (lib/assistant-entries.ts isNotStartedTask).
func notStartedTask(r *row, byID map[wireids.TodoID]*todo, plans map[string]assistantwire.TrayPlan) bool {
	t := byID[r.task.ID]
	if t == nil {
		t = r.task
	}
	if r.status != statusNotStarted || r.activity || closed(t) || (t.View == nil && agentTask(t)) {
		return false
	}
	if t.Kind == "concern" || t.ItemType == "concern" || (t.View != nil && t.View.Reason != assistantwire.TodoReasonRest) {
		return false
	}
	if t.Wait != nil || t.PrimaryWait != nil || t.ResultReport != nil || t.Check != nil ||
		(t.Supervision != nil && t.Supervision.Parked != nil) || reviewState(t) != "" {
		return false
	}
	if t.RepoGate != nil || t.PRStatus != nil || len(t.OtherPRs) > 0 {
		return false
	}
	for _, a := range t.Agents {
		if a.ReleasedAt.IsZero() && a.DismissedAt.IsZero() {
			return false
		}
	}
	return len(t.ActiveBlockers) == 0 && len(unmetPrerequisites(t, byID)) == 0 && (t.View != nil || !startInFlight(t, plans))
}

// internalPrerequisiteHandoff says the to-do's projected todo_handoff wait is a hold on an actual unmet prerequisite,
// not a supervisor's park or an unrelated hold (lib/assistant-entries.ts isInternalPrerequisiteHandoff).
func internalPrerequisiteHandoff(t *todo, byID map[wireids.TodoID]*todo) bool {
	if closed(t) || t.Wait == nil || t.Wait.Kind != assistantwire.TodoWaitKindTodoHandoff {
		return false
	}
	if sup := t.Supervision; sup != nil && (sup.State == reviewParked || sup.Parked != nil) {
		return false
	}
	if t.View != nil && t.View.Section == assistantwire.TodoListSectionCanWait {
		return false
	}
	if (t.PRStatus != nil && t.PRStatus.State == "open") || slices.ContainsFunc(t.OtherPRs, func(p assistantwire.TrayPR) bool { return p.State == "open" }) {
		return false
	}
	unmet := unmetPrerequisites(t, byID)
	if len(unmet) == 0 {
		return false
	}
	if target := strings.TrimSpace(string(t.Wait.HandoffTodoID)); target != "" {
		return slices.Contains(unmet, target)
	}
	return true
}

// parkedAncestor is the open ancestor of t (through part_of, cycle-safe) filed under Parked, "" for none; a closed
// ancestor ends the walk.
func parkedAncestor(t *todo, byID map[wireids.TodoID]*todo, parkedIDs map[wireids.TodoID]bool) wireids.TodoID {
	if len(parkedIDs) == 0 {
		return ""
	}
	seen := map[wireids.TodoID]bool{t.ID: true}
	parentID := wireids.TodoID(strings.TrimSpace(string(t.PartOf)))
	for parentID != "" && !seen[parentID] {
		seen[parentID] = true
		parent := byID[parentID]
		if parent == nil || closed(parent) {
			return ""
		}
		if parkedIDs[parent.ID] {
			return parent.ID
		}
		parentID = wireids.TodoID(strings.TrimSpace(string(parent.PartOf)))
	}
	return ""
}

// runsLive says something of the open task runs: an Agent works or waits between rounds, or background work runs.
func (b *book) runsLive(t *todo, status string) bool {
	return !closed(t) && (status == statusWorking || status == statusWaiting || b.taskBackgroundWork(t))
}

// visibleWaitingParent is the parent that carries a waiting step, "" when none: a visible parent carries its steps
// even when another conversation dispatched them.
func visibleWaitingParent(step *todo, slotIDs map[wireids.TodoID]bool, byID map[wireids.TodoID]*todo, open func(wireids.TodoID) bool, here func(*todo) *todo) wireids.TodoID {
	id := step.PartOf
	if id == "" || id == step.ID || !slotIDs[id] || !viewNeedsYou(step) ||
		strings.HasPrefix(string(step.ID), "todo_od_") {
		return ""
	}
	parent := byID[id]
	if parent == nil || parent.View == nil || parent.View.Steps == nil {
		return ""
	}
	if needs, _ := hubNeedsYou(here(parent), open); needs {
		return id
	}
	return ""
}

// byAsked orders cards oldest first, then by id.
func byAsked(a, b *proto.Interaction) int {
	if d := sign(byTime(a.CreatedAt, b.CreatedAt)); d != 0 {
		return d
	}
	return localeCompare(a.ID, b.ID)
}

// routing is where each pending card is homed: one task per card (lib/assistant-entries.ts taskRequestRouting).
type routing struct {
	b *book
	// conversationKey is the conversation's own session, "" when its computer is not known.
	conversationKey string
	listing         map[string][]wireids.TodoID
	asksOf          map[string][]*proto.Interaction
	// askOrder is asksOf's keys in the order their first card came, as the web's Map keeps them.
	askOrder []string
}

// request is one task's cards: its to-do (its park card dropped when homed elsewhere), its active Agents, those whose
// cards it homes (own), its linked park card, the cards routed to it, those not held by its supervisor, and its asks.
type request struct {
	todo                  *todo
	active, own           []assistantwire.TrayAgent
	linked                *proto.Interaction
	routed, ownAsks, asks []*proto.Interaction
}

func (b *book) taskRequestRouting(todos []*todo, conversation, conversationMachine string) *routing {
	r := &routing{b: b, listing: map[string][]wireids.TodoID{}, asksOf: map[string][]*proto.Interaction{}}
	for _, t := range todos {
		if !t.DoneAt.IsZero() {
			continue
		}
		linked := b.linkedParkInteraction(t)
		for _, a := range t.Agents {
			if !a.DismissedAt.IsZero() || (!a.ReleasedAt.IsZero() && (linked == nil || string(a.MachineID) != linked.MachineID || string(a.SessionID) != linked.SessionID)) {
				continue
			}
			k := sessionKey(string(a.MachineID), string(a.SessionID))
			if !slices.Contains(r.listing[k], t.ID) {
				r.listing[k] = append(r.listing[k], t.ID)
			}
		}
	}
	conversationKey := ""
	if conversationMachine != "" {
		conversationKey = sessionKey(conversationMachine, conversation)
	}
	r.conversationKey = conversationKey
	sorted := make([]*proto.Interaction, len(b.interactions))
	for i := range b.interactions {
		sorted[i] = &b.interactions[i]
	}
	slices.SortStableFunc(sorted, byAsked)
	for _, ix := range sorted {
		home := b.homeKey(ix)
		origin := sessionKey(ix.MachineID, ix.SessionID)
		key := home
		_, homeListed := r.listing[home]
		_, originListed := r.listing[origin]
		if conversationKey != "" && home == conversationKey && origin != conversationKey && !homeListed && originListed {
			key = origin
		}
		if _, ok := r.asksOf[key]; !ok {
			r.askOrder = append(r.askOrder, key)
		}
		r.asksOf[key] = append(r.asksOf[key], ix)
	}
	return r
}

// homeOf is the task an Agent's cards are homed under: the task the hub ties its session to when it lists it, else
// the first that lists it; "" for none.
func (r *routing) homeOf(machine, session string) wireids.TodoID {
	ids := r.listing[sessionKey(machine, session)]
	if s := r.b.session(machine, session); s != nil && s.Todo != nil && slices.Contains(ids, wireids.TodoID(s.Todo.ID)) {
		return wireids.TodoID(s.Todo.ID)
	}
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func (r *routing) requestsFor(source *todo) request {
	t := source
	if candidate := r.b.linkedParkInteraction(source); candidate != nil {
		if home := r.homeOf(candidate.MachineID, candidate.SessionID); home != "" && home != source.ID {
			t = withoutParkInteraction(source)
		}
	}
	q := request{todo: t}
	if t.DoneAt.IsZero() {
		q.active = active(t)
	}
	for _, a := range q.active {
		if r.homeOf(string(a.MachineID), string(a.SessionID)) == t.ID {
			q.own = append(q.own, a)
		}
	}
	q.linked = r.b.linkedParkInteraction(t)
	for _, a := range q.own {
		q.routed = append(q.routed, r.asksOf[sessionKey(string(a.MachineID), string(a.SessionID))]...)
	}
	for _, ix := range q.routed {
		if !ix.Delegating {
			q.ownAsks = append(q.ownAsks, ix)
		}
	}
	q.asks = q.ownAsks
	if q.linked != nil && !slices.ContainsFunc(q.ownAsks, func(ix *proto.Interaction) bool { return ix.ID == q.linked.ID }) {
		q.asks = append(slices.Clone(q.ownAsks), q.linked)
		slices.SortStableFunc(q.asks, byAsked)
	}
	return q
}

// newest orders rows by rank, then the latest anchor first.
func newest(a, b *row) int {
	if a.rank != b.rank {
		return a.rank - b.rank
	}
	return sign(byTime(b.at, a.at))
}

// byAnchor orders rows the web keeps without a rank (Shelved, Parked): the latest anchor first.
func byAnchor(a, b *row) int { return sign(byTime(b.at, a.at)) }

// dockRow is an Agent opened by hand the main conversation lists: asking or working.
type dockRow struct {
	session *proto.Session
	state   string
}

// dockAgents are the Agents going on that no task stands for, in the main conversation only: asking first, then the
// newest in its state (lib/todos.ts dockAgents).
func (b *book) dockAgents(sessions []*proto.Session, todos []*todo, conversation, main string) []dockRow {
	if main == "" || conversation != main {
		return nil
	}
	taskAgents := map[string]bool{}
	manual := map[string]bool{}
	for _, t := range todos {
		if t.Origin == "" {
			manual[string(t.ID)] = true
		} else if t.DoneAt.IsZero() {
			for _, a := range t.Agents {
				if a.ReleasedAt.IsZero() && a.DismissedAt.IsZero() {
					taskAgents[sessionKey(string(a.MachineID), string(a.SessionID))] = true
				}
			}
		}
	}
	var out []dockRow
	for _, shown := range b.foldRows(sessions) {
		s := shown.session
		if s.Assistant || (shown.state != stateNeedsYou && shown.state != stateWorking) {
			continue
		}
		if taskAgents[sessionKey(s.MachineID, s.SessionID)] {
			continue
		}
		if s.Todo != nil && !manual[s.Todo.ID] {
			continue
		}
		out = append(out, dockRow{session: s, state: shown.state})
	}
	slices.SortStableFunc(out, func(a, c dockRow) int {
		if (a.state == stateNeedsYou) != (c.state == stateNeedsYou) {
			if a.state == stateNeedsYou {
				return -1
			}
			return 1
		}
		if d := sign(byTime(c.session.StateSince, a.session.StateSince)); d != 0 {
			return d
		}
		return localeCompare(sessionKey(a.session.MachineID, a.session.SessionID), sessionKey(c.session.MachineID, c.session.SessionID))
	})
	return out
}

// taskRoots assigns each task row to its highest ancestor among the rows, through ancestors the rows do not hold;
// the members of a part_of cycle stay their own, and a tail joins the first member it reaches
// (lib/parked-task-roots.ts trayTaskRoots).
func taskRoots(items []*row, todos []*todo) map[wireids.TodoID]wireids.TodoID {
	roots := map[wireids.TodoID]wireids.TodoID{}
	var order []wireids.TodoID
	for _, it := range items {
		if it.task == nil {
			continue
		}
		if _, ok := roots[it.task.ID]; !ok {
			order = append(order, it.task.ID)
		}
		roots[it.task.ID] = it.task.ID
	}
	if len(roots) < 2 {
		return roots
	}
	parents := map[wireids.TodoID]wireids.TodoID{}
	for _, it := range items {
		if it.task != nil {
			parents[it.task.ID] = wireids.TodoID(strings.TrimSpace(string(it.task.PartOf)))
		}
	}
	for _, t := range todos {
		parents[t.ID] = wireids.TodoID(strings.TrimSpace(string(t.PartOf)))
	}
	for _, id := range order {
		path := []wireids.TodoID{id}
		root := id
		parent := parents[id]
		for parent != "" {
			if cycle := slices.Index(path, parent); cycle >= 0 {
				if cycle == 0 {
					root = id
				} else if i := slices.IndexFunc(path[cycle:], func(k wireids.TodoID) bool { _, ok := roots[k]; return ok }); i >= 0 {
					root = path[cycle+i]
				}
				break
			}
			path = append(path, parent)
			if _, ok := roots[parent]; ok {
				root = parent
			}
			parent = parents[parent]
		}
		roots[id] = root
	}
	return roots
}

// splitAnalysis sorts one conversation's entries (lib/assistant-entries.ts assistantEntries) with the round's
// shared list-wide analysis.
func (b *book) splitAnalysis(in *assistantwire.TrayInput, loc *time.Location, analysis *Analysis) entries {
	conversation, main := string(in.Conversation), string(in.Main)
	backgroundSupervisor := string(in.BackgroundSupervisor)
	todos := make([]*todo, len(in.Todos))
	for i := range in.Todos {
		todos[i] = &in.Todos[i]
	}
	now := ms(in.Now)
	conversationMachine := string(in.ConversationMachine)
	if conversationMachine == "" {
		for _, s := range b.list {
			if s.SessionID == conversation {
				conversationMachine = s.MachineID
				break
			}
		}
	}
	isMain := main != "" && main == conversation
	byID := make(map[wireids.TodoID]*todo, len(todos))
	for _, t := range todos {
		byID[t.ID] = t // the last of an id, as the web's Map keeps it
	}
	superseded := analysis.superseded
	var asking, deciding, verify, open, shelved, parked, review, finished []*row
	idle := map[wireids.TodoID]bool{}
	folded := map[string]bool{}
	slots := taskSlots(conversation, in.Cards, in.Feed, in.Plans, todos, byID, isMain)
	openOf := openByView(byID)
	// here is the to-do as this conversation counts it: a quiet one that is explicitly the owner's is not held back.
	here := func(t *todo) *todo {
		supervises := t.Supervision != nil && t.Supervision.Supervisor == conversation
		if !t.Quiet || (!isMain && !supervises) || !ownersOwn(t) {
			return t
		}
		c := *t
		c.Quiet = false
		return &c
	}
	// The hub counts a parent once: its waiting steps are its rows, even from another conversation.
	carried := map[wireids.TodoID]wireids.TodoID{}
	stepRows := map[wireids.TodoID][]*row{}
	var stepOrder []wireids.TodoID
	slotIDs := map[wireids.TodoID]bool{}
	for _, s := range slots {
		slotIDs[s.todo] = true
	}
	for _, step := range todos {
		parent := visibleWaitingParent(step, slotIDs, byID, openOf, here)
		if parent == "" {
			continue
		}
		if _, ok := stepRows[parent]; !ok {
			stepRows[parent] = nil
			stepOrder = append(stepOrder, parent)
		}
		carried[step.ID] = parent
		if !slotIDs[step.ID] {
			slots = append(slots, &slot{id: "task:" + string(step.ID), todo: step.ID, at: step.CreatedAt, updated: step.UpdatedAt})
		}
	}
	var slotTodos []*todo
	for _, s := range slots {
		if t := byID[s.todo]; s.todo != "" && t != nil {
			slotTodos = append(slotTodos, t)
		}
	}
	route := b.taskRequestRouting(slotTodos, conversation, conversationMachine)
	for _, card := range slots {
		source := byID[card.todo]
		if card.todo == "" || source == nil {
			continue // a plan task with no to-do yet is its plan's row; a to-do the hub no longer sends is finished
		}
		q := route.requestsFor(source)
		t := q.todo
		status := b.entryStatus(t, in.Plans)
		if len(q.own) < len(q.active) {
			status = withNeeds(status, b.status(withAgents(t, q.own)))
		}
		if status == statusNotStarted && t.DoneAt.IsZero() {
			if rolled := b.activeSubtaskStatus(t.ID, todos); rolled != "" {
				status = rolled
			}
		}
		key := "task:" + string(t.ID)
		isSuperseded := superseded[t.ID] || supersededByView(t)
		bkt := b.cardBucket(card, t, in.Plans, now, loc, isSuperseded)
		if bkt == bucketShelved && status == statusWorking {
			bkt = bucketOpen // a parent's own time can be stale while a child works
		}
		countsOpen := bkt == bucketOpen
		supervised := t.Supervision != nil && t.Supervision.Supervisor != ""
		held := len(q.routed) > 0 && len(q.ownAsks) == 0
		supervisedInterrupted := status == statusInterrupted && supervised
		var waits bool
		if status == statusFailed {
			waits = bkt == bucketOpen && !supervised
		} else {
			waits = t.DoneAt.IsZero() && waitsOnYou(status) && !supervisedInterrupted && !held
		}
		decision := taskAwaitsDecision(t)
		d := heldDelivery(t)
		deliveryApproval := d != nil && d.Unblock == "user"
		userCheck := t.DoneAt.IsZero() && reviewState(t) == reviewUserCheck
		// own: the to-do is the owner's here by itself; hub: and has a row of its own, its parent's not carrying it.
		own, hubKnown := hubNeedsYou(here(t), func(wireids.TodoID) bool { return false })
		own = own && !askedElsewhere(t, status, &q)
		parent, isStep := carried[t.ID]
		hub := own && (!isStep || !openOf(parent))
		asks := q.asks
		if isMain {
			asks = mainAsks(t, own, hubKnown, asks)
		}
		item := &row{key: key, task: t, status: status, asks: asks, countsOpen: countsOpen, rank: todoRank(t, status), at: card.at,
			stays: staysAfterAsks(t, status)}
		if len(asks) > 0 {
			item.firstAsk = asks[0].CreatedAt
		}
		hiddenDecision := !deliveryApproval && status != statusNeedsYou && (decision || userCheck) && decisionHidden(t)
		reviewNow := reviewState(t)
		switch {
		// a quiet step nobody passed to the owner is no part of its parent's row: it is listed as any task of its own
		case isStep && (!isMain || !t.Quiet || own || len(asks) > 0):
			if len(asks) > 0 || (!hiddenDecision && (waits || decision || deliveryApproval || userCheck)) {
				stepRows[parent] = append(stepRows[parent], item)
			}
		case len(asks) > 0 && !closedForHistory(t):
			asking = append(asking, item)
		case (hubKnown && hub) || (!hubKnown && (waits || decision || deliveryApproval)):
			if !hiddenDecision {
				deciding = append(deciding, item)
			}
		case userCheck && t.DecisionLater == nil:
			verify = append(verify, item)
		case t.ResultReport != nil && t.ResultReport.State != "delivered":
			open = append(open, item)
		case underReview(t, status):
			review = append(review, item)
		case reviewNow != reviewPending && !internalPrerequisiteHandoff(t, byID) && b.triage(t, now, loc, isSuperseded).section == sectionParked:
			parked = append(parked, item)
		case bkt == bucketOpen || reviewNow == reviewPending:
			item.activity = b.taskBackgroundWork(t)
			if bkt == bucketOpen && reviewNow != reviewPending && !item.activity && !b.runsLive(t, status) {
				idle[t.ID] = true
			}
			open = append(open, item)
		case bkt == bucketShelved:
			item.countsOpen = false
			shelved = append(shelved, item)
		default:
			// finished work the conversation handed out, for a day after it finished, seen or not (#10922)
			tr := b.triage(t, now, loc, isSuperseded)
			ended := finishedAt(t, tr)
			seenAt := ms(t.SeenAt)
			if (tr.section == sectionJustDone || tr.section == sectionDone) && status != statusFailed && t.Origin != "" && ended > 0 &&
				now-ended < justDone.Milliseconds() {
				item.ended = ended
				item.fresh = t.SeenAt.IsZero() || seenAt < ended
				finished = append(finished, item)
			}
			continue
		}
		for _, a := range q.active {
			folded[sessionKey(string(a.MachineID), string(a.SessionID))] = true
		}
		if q.linked != nil {
			folded[sessionKey(q.linked.MachineID, q.linked.SessionID)] = true
		}
	}

	// A parked task's idle open subtasks wait with it: filed under Parked, where they fold under that ancestor.
	if len(parked) > 0 && len(idle) > 0 {
		parkedIDs := map[wireids.TodoID]bool{}
		for _, it := range parked {
			parkedIDs[it.task.ID] = true
		}
		childrenOf := map[wireids.TodoID][]*todo{}
		for _, t := range todos {
			parent := wireids.TodoID(strings.TrimSpace(string(t.PartOf)))
			if parent == "" || closed(t) {
				continue
			}
			childrenOf[parent] = append(childrenOf[parent], t)
		}
		live := map[wireids.TodoID]bool{}
		liveOf := func(t *todo) bool {
			known, ok := live[t.ID]
			if !ok {
				known = b.runsLive(t, b.status(t))
				live[t.ID] = known
			}
			return known
		}
		var subtreeRuns func(wireids.TodoID, map[wireids.TodoID]bool) bool
		subtreeRuns = func(id wireids.TodoID, seen map[wireids.TodoID]bool) bool {
			for _, child := range childrenOf[id] {
				if seen[child.ID] {
					continue
				}
				seen[child.ID] = true
				if liveOf(child) || subtreeRuns(child.ID, seen) {
					return true
				}
			}
			return false
		}
		for i := len(open) - 1; i >= 0; i-- {
			it := open[i]
			if it.task == nil || !idle[it.task.ID] {
				continue
			}
			if parkedAncestor(it.task, byID, parkedIDs) == "" || subtreeRuns(it.task.ID, map[wireids.TodoID]bool{it.task.ID: true}) {
				continue
			}
			open = slices.Delete(open, i, i+1)
			parked = append(parked, it)
		}
	}

	// A pending step needs its own row when its parent has no visible Needs you row.
	if len(stepOrder) > 0 {
		visible := map[wireids.TodoID]bool{}
		for _, it := range asking {
			visible[it.task.ID] = true
		}
		for _, it := range deciding {
			visible[it.task.ID] = true
		}
		for _, parent := range stepOrder {
			if visible[parent] {
				continue
			}
			for _, step := range stepRows[parent] {
				if len(step.asks) > 0 {
					asking = append(asking, step)
				} else {
					deciding = append(deciding, step)
				}
			}
		}
	}

	// Agents that belong to no task, the main conversation's only: asking ones wait on the user, working ones run.
	var agentsAsking, agentsRunning []*row
	for _, dock := range b.dockAgents(b.list, todos, conversation, main) {
		s := dock.session
		sk := sessionKey(s.MachineID, s.SessionID)
		if folded[sk] || s.SessionID == backgroundSupervisor {
			continue
		}
		agentAsks := route.asksOf[sk]
		var userAsks []*proto.Interaction
		for _, ix := range agentAsks {
			if !ix.Delegating {
				userAsks = append(userAsks, ix)
			}
		}
		userAsks = slices.DeleteFunc(userAsks, func(ix *proto.Interaction) bool { return !directAsk(ix) })
		it := &row{key: "agent:" + sk, session: s, asks: userAsks}
		if dock.state == stateNeedsYou && len(userAsks) > 0 {
			it.firstAsk = userAsks[0].CreatedAt
			agentsAsking = append(agentsAsking, it)
		} else { // an ordinary permission or a dialog of its own is answered on its own page
			it.asks = nil
			agentsRunning = append(agentsRunning, it)
		}
	}
	if isMain && backgroundSupervisor != "" && backgroundSupervisor != conversation {
		for _, sk := range route.askOrder {
			if folded[sk] {
				continue
			}
			var asks []*proto.Interaction
			for _, ix := range route.asksOf[sk] {
				if !ix.Delegating && ix.SessionID == backgroundSupervisor && sessionKey(ix.MachineID, ix.SessionID) == sk {
					asks = append(asks, ix)
				}
			}
			if len(asks) > 0 {
				agentsAsking = append(agentsAsking, &row{key: "agent:" + sk, asks: asks, firstAsk: asks[0].CreatedAt})
			}
		}
	}

	var plansWaiting []*row
	for _, id := range slices.Sorted(maps.Keys(in.Plans)) {
		p := in.Plans[id]
		if ((isMain && p.Space != "health") || p.Conversation == conversation) && p.State == "open" {
			plansWaiting = append(plansWaiting, &row{key: "plan:" + string(p.ID), createdAt: p.CreatedAt})
		}
	}
	slices.SortStableFunc(plansWaiting, func(a, c *row) int {
		if d := sign(byTime(a.createdAt, c.createdAt)); d != 0 {
			return d
		}
		return localeCompare(a.key, c.key)
	})
	var messages []*row
	for i := range in.Feed {
		if messageWaits(&in.Feed[i]) {
			messages = append(messages, &row{key: "message:" + in.Feed[i].ID})
		}
	}

	askingAll := append(slices.Clone(asking), agentsAsking...)
	slices.SortStableFunc(askingAll, func(a, c *row) int { return sign(byTime(a.firstAsk, c.firstAsk)) })
	slices.SortStableFunc(deciding, newest)
	asked := len(askingAll) // each keeps its row: it has cards of its own
	var needsYou, sessionless []*row
	if isMain {
		sessionless = b.sessionlessCards()
	}
	for _, it := range slices.Concat(askingAll, sessionless, plansWaiting, deciding, messages) {
		if it.task != nil {
			if steps, ok := stepRows[it.task.ID]; ok {
				it.steps = steps
				d := heldDelivery(it.task)
				if !(len(steps) > 0 || len(it.asks) > 0 || taskAwaitsDecision(it.task) || (d != nil && d.Unblock == "user") || waitsOnYou(it.status)) {
					continue
				}
			}
		}
		needsYou = append(needsYou, it)
	}
	listed := map[string]bool{}
	for _, it := range needsYou {
		for _, part := range append([]*row{it}, it.steps...) {
			for _, ix := range part.asks {
				listed[ix.ID] = true
			}
		}
	}
	needsYou = slices.Insert(needsYou, asked, route.ownCards(conversation, route.conversationKey, isMain, listed)...)

	slices.SortStableFunc(open, newest)
	slices.SortStableFunc(shelved, byAnchor)

	// Partition open and shelved tasks into live execution rows (running) vs folded backlog (not_started,
	// queued without an active Agent, 48h+ shelved, or silent tasks with no active Agent). Fold by part_of
	// so a parent stays in running whenever any descendant in its group is actively executing.
	allCandidates := slices.Concat(open, shelved)
	candidateRoots := taskRoots(allCandidates, todos)
	activeGroups := map[wireids.TodoID]bool{}
	for _, it := range open {
		if it.task == nil {
			continue
		}
		if b.isActiveExecutionRow(it, in.Starts) {
			root := candidateRoots[it.task.ID]
			if root == "" {
				root = it.task.ID
			}
			activeGroups[root] = true
		}
	}
	var activeOpen, backlog []*row
	for _, it := range open {
		if it.task == nil {
			activeOpen = append(activeOpen, it)
			continue
		}
		root := candidateRoots[it.task.ID]
		if root == "" {
			root = it.task.ID
		}
		if activeGroups[root] {
			activeOpen = append(activeOpen, it)
		} else {
			backlog = append(backlog, it)
		}
	}
	for _, it := range shelved {
		if it.task == nil {
			continue
		}
		root := candidateRoots[it.task.ID]
		if root == "" {
			root = it.task.ID
		}
		if activeGroups[root] && it.task.ID == root {
			activeOpen = append(activeOpen, it)
		} else if !activeGroups[root] {
			backlog = append(backlog, it)
		}
	}
	if isMain {
		backlog = slices.DeleteFunc(backlog, func(it *row) bool {
			return foreignToConversation(it.task, conversation)
		})
		parked = slices.DeleteFunc(parked, func(it *row) bool {
			return foreignToConversation(it.task, conversation)
		})
	}

	running := append(activeOpen, agentsRunning...)
	runningRoots := taskRoots(running, todos)
	counted := map[wireids.TodoID]bool{}
	for _, it := range activeOpen {
		if it.task != nil {
			root, ok := runningRoots[it.task.ID]
			if !ok {
				root = it.task.ID
			}
			counted[root] = true
		}
	}
	backlogRoots := taskRoots(backlog, todos)
	backlogTop := map[wireids.TodoID]bool{}
	for _, it := range backlog {
		if it.task != nil {
			root, ok := backlogRoots[it.task.ID]
			if !ok {
				root = it.task.ID
			}
			backlogTop[root] = true
		}
	}
	slices.SortStableFunc(verify, newest)
	slices.SortStableFunc(parked, byAnchor)
	slices.SortStableFunc(review, newest)
	sort.SliceStable(finished, func(i, j int) bool {
		if finished[i].ended != finished[j].ended {
			return finished[i].ended > finished[j].ended
		}
		return finished[i].task.ID < finished[j].task.ID
	})
	return entries{
		needsYou:     needsYou,
		verify:       verify,
		running:      running,
		backlog:      backlog,
		parked:       parked,
		review:       review,
		finished:     finished,
		runningRoots: runningRoots,
		backlogRoots: backlogRoots,
		runningCount: len(counted) + len(agentsRunning),
		backlogCount: len(backlogTop),
	}
}

// startFor is how long the start of an Agent may take, until its computer lists it.
const startFor = nodeproto.SessionStartSeconds * time.Second

// isActiveExecutionRow says something of the task goes on: an Agent works on it, is being started or has background work,
// or its finished work waits to be checked. The rest is backlog, folded and not counted: a task nobody started, one that
// waits for another to-do, a date, its turn or an event (planned or not), one whose start nothing came of, and one whose
// Agent stopped with nothing to check. Only the manager knows a start is on its way (starts): the plan, its queue and the
// to-do read the same after one that got no answer, and beside the stopped Agent of the stage before.
func (b *book) isActiveExecutionRow(r *row, starts map[wireids.TodoID]time.Time) bool {
	if r.task == nil {
		return true
	}
	t := r.task
	if t.ResultReport != nil && t.ResultReport.State != "delivered" {
		return true
	}
	if reviewState(t) == reviewPending || r.activity {
		return true
	}
	if at, ok := starts[t.ID]; ok && b.now.Sub(at) < startFor {
		return true
	}
	switch r.status {
	case statusWorking, statusUsageLimit:
		return true
	case statusUnread: // its owner's to check; a supervised one's review is pending while it is to be checked (above)
		return t.Supervision == nil || t.Supervision.Supervisor == "" || slices.ContainsFunc(active(t), b.agentGoesOn)
	case statusWaiting, statusFollowUp: // for another task, Agent or event, or stopped
		return slices.ContainsFunc(active(t), b.agentGoesOn)
	case statusNeedsYou, statusInterrupted:
		return len(active(t)) > 0
	case statusQueued:
		if len(active(t)) == 0 {
			return false
		}
		// A queued view may coexist with a live foreground Agent; only fold unstaffed/idle queued rows.
		live, withoutView := *r, *t
		withoutView.View = nil
		live.task, live.status = &withoutView, b.status(&withoutView)
		return live.status != statusInterrupted && b.isActiveExecutionRow(&live, starts)
	}
	return false
}

// agentGoesOn says the Agent works or will in a moment: it is being started, was linked just now and its computer has not
// listed it yet, or its failed model call is retried by itself.
func (b *book) agentGoesOn(a assistantwire.TrayAgent) bool {
	if a.StartError != "" {
		return false
	}
	s := b.session(string(a.MachineID), string(a.SessionID))
	if s == nil {
		return b.now.Sub(a.LinkedAt) < startFor
	}
	return s.Starting || b.foldedState(s) == stateWorking || s.Work != nil && s.Work.On == proto.WaitTransient && agentWaits(s)
}

// foreignToConversation reports whether a task belongs to another conversation rather than
// this conversation (or an unowned/manual task). Used in the main conversation to keep other
// conversations' inactive backlog and parked items out of main's progress tray.
func foreignToConversation(t *todo, conversation string) bool {
	if t == nil {
		return false
	}
	sup := ""
	if t.Supervision != nil {
		sup = t.Supervision.Supervisor
	}
	if sup == conversation || t.Origin == conversation {
		return false
	}
	return t.Origin != "" || sup != ""
}
