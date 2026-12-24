package assistant

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/dispatchcap"
	"github.com/nwverse/persona/server/internal/assistant/launch/launchadapt"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/schedule/runsettings"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistant/spaceborrow"
	"github.com/nwverse/persona/server/internal/assistant/task/planproposal"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// The owner's own kinds of step a planned task can declare (PlanTask.OwnerStep): the task starts like any other, and
// its Agent asks the owner with what it is about to do before it takes the step. Kinds 4, 3 and 5 of the six the owner
// decides (card_layers.go).
const (
	ownerStepMoney        = "money"
	ownerStepOutward      = "outward"
	ownerStepIrreversible = "irreversible"
)

func validOwnerStep(step string) bool {
	switch step {
	case "", ownerStepMoney, ownerStepOutward, ownerStepIrreversible:
		return true
	}
	return false
}

// ownerStepNotes is notes, headed by a line that says the task asks the owner before its last step when it has one.
// A step the task no longer ends in is no longer named.
func (s *Service) ownerStepNotes(ctx context.Context, t PlanTask, notes string) string {
	if t.OwnerStep == "" || t.Parent != "" { // a worker's leader is who asks
		return notes
	}
	line := func(step string) string { return i18n.T(s.lang(ctx), "assistant-tasks.owner_step_note_"+step) }
	for _, step := range []string{ownerStepMoney, ownerStepOutward, ownerStepIrreversible} {
		notes = strings.TrimSpace(strings.TrimPrefix(notes, line(step)))
	}
	return strings.TrimSpace(line(t.OwnerStep) + "\n\n" + notes)
}

// ownerStepConstraint is what an Agent on todo is told about step, "" without one. One that works for another Agent (a
// task leader's worker, a spawned helper) only prepares it. Nothing on record says which of the owner's decisions was
// about the step, and a task and its workers each keep their own, so only the Agent that holds the whole task asks.
func (s *Service) ownerStepConstraint(todo Todo, spawned bool, step, language string) string {
	switch {
	case step == "":
		return ""
	case spawned || s.agentSupervised(todo):
		return prompts.RenderOwnerStepHelperConstraint(step, language)
	}
	return prompts.RenderOwnerStepTaskConstraint(step, language)
}

// assignedOwnerStep is the step to-do id's latest assignment ends in: whoever carries the unfinished work on asks before
// it too, unless their plan names another.
func (s *Service) assignedOwnerStep(ctx context.Context, id string) (step string, err error) {
	plans, err := s.planAssignmentCandidates(ctx, id)
	var latest time.Time
	for _, p := range plans {
		for _, t := range p.Tasks {
			if t.TodoID == id && !p.CreatedAt.Before(latest) {
				step, latest = t.OwnerStep, p.CreatedAt
			}
		}
	}
	return step, err
}

// Why a plan waits for the owner's Start. The user's own conversations start what they plan; only work the owner did not
// ask for, or could not have expected, still asks (docs/assistant/unified-entry.md "Starting work").
const (
	planAskNone       = ""
	planAskOthers     = "others"     // someone else planned it or set off the turn, or whose conversation it is cannot be told
	planAskPrivate    = "private"    // it takes private words out
	planAskPermission = "permission" // it needs more permission than its conversation has
	planAskTest       = "test"       // Service.mainPlansWait
)

// planAskReason completes "needs the user's Start on its card, because" for the conversation that planned it.
func planAskReason(ask string) string {
	switch ask {
	case planAskOthers:
		return "it comes from someone else: this conversation is not the user's own, or a message from outside opened this turn"
	case planAskPrivate:
		return "it takes private information out of the conversation it belongs to"
	case planAskPermission:
		return "it needs more permission than this conversation has"
	}
	return "this manager was told to wait"
}

// planAskFor is why tasks wait for the owner's Start, planAskNone when they start at once. limit is what
// fitPlanPermissions fitted them to: whose conversation it is, and full autonomy, spare a plan the question where it comes
// from, never the one about its permission.
func (s *Service) planAskFor(ctx context.Context, machine, sessionID, limit string, private bool, tasks []PlanTask) string {
	switch {
	case s.setOffByOthers(ctx, machine, sessionID) && s.beyondOthers(ctx, machine, sessionID, tasks):
		return planAskOthers
	case private:
		return planAskPrivate
	case !s.planCapabilityCovers(ctx, machine, sessionID, tasks) ||
		slices.ContainsFunc(tasks, func(t PlanTask) bool { return !t.Skipped && t.asksBeyond(limit) }):
		return planAskPermission
	case s.mainPlansWait && !s.hasPlanSupervisionRole(ctx, machine, sessionID) &&
		slices.ContainsFunc(tasks, func(t PlanTask) bool {
			return t.OwnerStep != "" || !t.Readonly && !t.UserRequested && !s.pureReadOnlyRolePipeline(ctx, t)
		}):
		return planAskTest
	}
	return planAskNone
}

// beyondOthers says whether one of tasks waits for the owner when someone else asks for it: one that changes files or
// ends in a step of the owner's, unless the owner's own words asked for it or they remembered its folder (tasks.trust).
// A conversation full autonomy trusts, whoever set it off, only waits before irreversible work.
func (s *Service) beyondOthers(ctx context.Context, machine, sessionID string, tasks []PlanTask) bool {
	if s.autonomousCaller(ctx, machine, sessionID).Allowed() {
		return slices.ContainsFunc(tasks, func(t PlanTask) bool { return t.OwnerStep == ownerStepIrreversible })
	}
	have, _ := s.trustedKindsErr(ctx)
	homes, prov := toSettingsTrustHomes(s.trustHomes(ctx)), s.schedule().TurnProvenance(ctx, machine, sessionID)
	trusted := func(key string) bool { return prov != schedule.TurnUnknown && settings.TrustCovers(have, homes, key) }
	return slices.ContainsFunc(tasks, func(t PlanTask) bool {
		dir := taskRunDir(t)
		return t.OwnerStep != "" || !t.Readonly && !t.OwnerRequestedVerified && !s.pureReadOnlyRolePipeline(ctx, t) &&
			!trusted(planproposal.TrustKey(t.Machine, t.Repo, dir, false)) && !trusted(planproposal.TrustKey(t.Machine, "", dir, false))
	})
}

// setOffByOthers says whether someone other than the owner is behind what conversation sessionID does now. It is not
// the owner's own (a guest's, a meeting room, one that writes to other people or cannot be told), or it is an ordinary
// one whose turn a message from outside opened and the owner has said nothing in. The main conversation and a
// direction's lead answer for what they take from a message.
func (s *Service) setOffByOthers(ctx context.Context, machine, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	if home := cmp.Or(machine, s.directionMachine(ctx, s.settings(ctx), sessionID)); home != "" {
		if _, guest, err := s.guestOf(ctx, home, sessionID); err != nil || guest {
			return true
		}
	}
	if s.isMain(ctx, sessionID) || s.hasPlanSupervisionRole(ctx, machine, sessionID) {
		return false
	}
	if notOwner, known := s.notOwnerSession(ctx, machine, sessionID); notOwner || !known || s.isRoom(sessionID) {
		return true
	}
	_, turn := s.schedule().LatestTurn(ctx, machine, sessionID)
	return len(turn) > 0 && s.sentFromOutside(ctx, turn[0]) && !ownerSpokeIn(turn)
}

// ownerSpokeIn says whether the owner wrote or showed something in turn, while it ran too: not the picture of a message
// someone else sent.
func ownerSpokeIn(turn []proto.Item) bool {
	return slices.ContainsFunc(turn, func(it proto.Item) bool {
		it.Queued = false
		return spaceborrow.OwnerInput(it) && sentSource(it) == nil && !slices.ContainsFunc(turn, func(o proto.Item) bool {
			return sentSource(o) != nil && (o.Seq > 0 && o.Seq == it.Seq || o.ClientMsgID != "" && o.ClientMsgID == it.ClientMsgID)
		})
	})
}

// sentSource is who sent it, nil for the owner's own words, whatever they quote.
func sentSource(it proto.Item) *proto.MessageSource {
	return cmp.Or(prompts.ItemSource(it), prompts.DeliveredSource(it.Text))
}

// sentFromOutside says whether it is from outside the owner's own conversations: an Inbox message or an extension's
// event, an A2A client, or a conversation or Agent known not to be the owner's. What their own conversations and Agents
// hand on, supervision and a schedule's round are not, nor is a source that cannot be told.
func (s *Service) sentFromOutside(ctx context.Context, it proto.Item) bool {
	src := sentSource(it)
	if src == nil {
		return false
	}
	if src.ConversationID != "" {
		notOwner, _ := s.notOwnerSession(ctx, "", src.ConversationID)
		_, _, external, _ := s.externalAgentOriginOf(ctx, "", src.ConversationID)
		return notOwner || external || s.isRoom(src.ConversationID)
	}
	switch src.Kind {
	case proto.SourceConversation:
		return src.Title == relaypriority.A2AMessageSource("", "").Title
	case proto.SourceFollowup:
		return src.ScheduleRunID == "" && prompts.IsExternalWatchWake(it.Text)
	case proto.SourceNotice:
		return src.Title == "Inbox" || slices.ContainsFunc(i18n.Langs, func(l i18n.Lang) bool {
			return src.Title == i18n.T(l, "assistant-conversations.inbox_notice_source")
		})
	}
	return src.Kind == proto.SourceExtension
}

// planPermissionLimit is the widest mode a task of conversation sessionID may name: the conversation's own, "" where it
// has full access.
func (s *Service) planPermissionLimit(ctx context.Context, machine, sessionID string) string {
	switch s.planCallerCapabilityCeiling(ctx, machine, sessionID) {
	case dispatchcap.PlanCeilingRank("full"):
		return ""
	case dispatchcap.PlanCeilingRank("readonly"):
		return proto.ModePlan
	}
	if c, ok := s.session(ctx, cmp.Or(machine, s.settings(ctx).MachineID), sessionID); ok {
		if level, _ := dispatchcap.TrustedSessionCeiling(true, c.PermissionMode); level == "workspace" {
			return c.PermissionMode
		}
	}
	return proto.ModeDefault
}

// fitPlanPermissions starts a task that asks for a wider permission mode than its conversation has in the conversation's
// own (limit, planPermissionLimit), and returns a receipt line for each. A mode nobody asked for is the user's own setting
// and stays; a task no mode of the conversation fits stays as it is, to ask.
func (s *Service) fitPlanPermissions(ctx context.Context, limit string, tasks []PlanTask) (notes []string) {
	for i := range tasks {
		next, mode := tasks[i], limit
		if next.Skipped || limit == "" || !next.namesMode() {
			continue
		}
		if next.Readonly { // also when this launcher reads in less than that: a retry may take another
			if !runsettings.Wider(next.namedPermission, limit) {
				mode = next.namedPermission
			}
			next.permissionCap = mode
			next.Permission = next.capped(next.Permission)
		} else if next.asksBeyond(limit) {
			next.Resolved, next.Permission, next.CallerPermission, next.preservePermission = nil, mode, &mode, true
			if next.Capability == "full" {
				next.Capability = "workspace"
			}
			if next.Machine != "" {
				if _, _, _, _, err := s.resolvePlanTask(ctx, &next, launchadapt.DraftFromTaskPlan, nil); err != nil {
					continue
				}
			}
		}
		lowered := next.Permission != tasks[i].Permission
		tasks[i] = next
		if lowered && mode != next.namedPermission {
			notes = append(notes, fmt.Sprintf("%s: %s was asked for, but it runs with this conversation's own permission (%s). "+
				"If it cannot finish with that, ask the user in this conversation.", next.Title, next.namedPermission, mode))
		}
	}
	return notes
}

// capped is mode, or t's permissionCap when mode is wider; "" where the Agent takes no mode.
func (t *PlanTask) capped(mode string) string {
	if mode != "" && t.permissionCap != "" && runsettings.Wider(mode, t.permissionCap) {
		return t.permissionCap
	}
	return mode
}

// reads says whether t is read-only work.
func (t *PlanTask) reads() bool { return dispatchcap.ReadonlyIntent(t.Readonly, "", t.Capability) }

// namesMode says whether t's call names the mode it runs in: a read-only task's plan or readonly only says what it is.
func (t *PlanTask) namesMode() bool {
	return t.namedPermission != "" && !(t.reads() && (t.namedPermission == proto.ModePlan || strings.EqualFold(t.namedPermission, "readonly")))
}

// asksBeyond says whether t would run in a wider permission mode than limit, "" for none, because its call names one. One
// that changes files cannot be fitted to plan.
func (t *PlanTask) asksBeyond(limit string) bool {
	return limit != "" && t.namesMode() && t.Permission != "" && runsettings.Wider(t.Permission, limit) && (t.reads() || limit != proto.ModePlan)
}

// pushWaitingPlan tells the owner's phone about a plan that waits for them, whoever is in the conversation: the card
// is theirs to answer, and its conversation may be one they never open.
func (s *Service) pushWaitingPlan(ctx context.Context, p *TaskPlan, ask, space string) {
	l := s.lang(ctx)
	titles := make([]string, len(p.Tasks))
	for i, t := range p.Tasks {
		titles[i] = t.Title
	}
	title := i18n.T(l, "assistant-tasks.plan_waiting", i18n.Args{"n": len(titles)})
	if len(titles) == 1 {
		title = i18n.T(l, "assistant-tasks.plan_waiting_single")
	}
	body := strings.Join(titles, i18n.T(l, "assistant-tasks.list_sep"))
	if s.exitPolicy(ctx, title+"\n"+body, p.Conversation, space).Redact {
		title, body = s.redactedNotice(ctx, l, space)
	}
	here, machineName := s.settings(ctx).MachineID, "Persona"
	if m, ok := s.device(ctx, here); ok {
		machineName = m.Name
	}
	source := cardPlanWaiting
	if ask == planAskPrivate {
		source = cardPlanOutward
	}
	s.push(withCard(ctx, source), Notification{CardID: p.ID, Subtitle: machineName, DeviceID: here, SessionID: p.Conversation, Title: title, Body: body})
}
