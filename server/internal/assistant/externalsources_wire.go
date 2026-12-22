package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/externalsources"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// The external sources' side of the root package (#7891, internal/assistant/externalsources): the component on a
// Service, the Host it reaches the rest of the assistant through, and the names the rest of the package reads it by.

// externalSources is the Service's external sources component (internal/assistant/externalsources). The component
// holds no state of its own, so a Service makes it at each use, a Service a test builds as a literal too, and keeps no
// field for it.
func (s *Service) externalSources() *externalsources.Component {
	return externalsources.New(externalSourcesHost{s, s, s})
}

// The names the rest of the package reads the component by, each forwarding to it, so that its callers compile
// unchanged: dispatch_guard.go and orchestration_policy.go (#19908's lane), the inbox commit in taskroutes_wire.go, the
// tools' switch (tools.go), the modules' tool list (modules.go), the Inbox's watch delivery and the root's tests. They
// are the move's debt, listed in externalsources.map: each goes once its callers name the component themselves.

const (
	externalSourcesReadTool  = externalsources.ReadTool
	externalSourcesWriteTool = externalsources.WriteTool
	watchSourceTool          = externalsources.WatchTool
)

type (
	externalSourceStore = externalsources.SourceStore
	externalWatchStore  = externalsources.WatchStore
)

// externalSourceToolCaller says whether the external source tools serve this conversation
// (externalsources.Component.ToolCaller).
func (s *Service) externalSourceToolCaller(ctx context.Context, machine, session string) bool {
	return s.externalSources().ToolCaller(ctx, machine, session)
}

// externalSourceTools are the external source tools this conversation gets (externalsources.Component.SourceTools).
func (s *Service) externalSourceTools(ctx context.Context, machine, session string) []proto.Tool {
	return s.externalSources().SourceTools(ctx, machine, session)
}

// externalWatchTools are the watch_source tool, when this conversation gets it (externalsources.Component.WatchTools).
func (s *Service) externalWatchTools(ctx context.Context, machine, session string) []proto.Tool {
	return s.externalSources().WatchTools(ctx, machine, session)
}

// externalDirectionExists says whether direction id exists (externalsources.Component.DirectionExists).
func (s *Service) externalDirectionExists(ctx context.Context, id assistantwire.ExternalTargetID) (bool, error) {
	return s.externalSources().DirectionExists(ctx, id)
}

// broadcastWatchesChanged tells the apps that the watch rules changed.
func (s *Service) broadcastWatchesChanged(ctx context.Context) {
	s.broadcastEvent(ctx, assistantwire.ExternalWatchesChangedEvent{Type: assistantwire.EventExternalWatchesChanged})
}

// externalSourcesHost is the external sources component's Host: the Service it forwards to, held in a field
// (platform_host.go says why). It answers in the narrow words the Host asks in, so that no root type (the Settings,
// the direction book, a to-do, a track) reaches the component.
type externalSourcesHost struct {
	platform.Base
	platform.Request
	s *Service
}

var _ externalsources.Host = externalSourcesHost{}

func (h externalSourcesHost) AuditFleetAutonomy(ctx context.Context, machine string, session string, toolName string, op string, setting string, summary string, before json.RawMessage, after json.RawMessage, restoreTool string, restoreArgs json.RawMessage, class proto.DecisionClass, save func(context.Context) error) error {
	return h.s.auditFleetAutonomy(ctx, machine, session, toolName, op, setting, summary, before, after, restoreTool, restoreArgs, class, save)
}

// CardWait is settingCardWait, which tests shorten.
func (h externalSourcesHost) CardWait() time.Duration { return settingCardWait }

// Direction reads the direction book (directions.go) under its lock.
func (h externalSourcesHost) Direction(ctx context.Context, id string) (name string, exists, loaded bool) {
	book := &h.s.directions
	book.mu.Lock()
	defer book.mu.Unlock()
	if !h.s.directionsLocked(ctx) {
		return "", false, false
	}
	d := book.m[id]
	if d == nil {
		return "", false, true
	}
	return d.Name, true, true
}

func (h externalSourcesHost) DispatchScheduleGuard(ctx context.Context, machine string, self string) error {
	return h.s.dispatchScheduleGuard(ctx, machine, self)
}

func (h externalSourcesHost) EnsureTodosLoaded(ctx context.Context) error {
	return h.s.ensureTodosLoaded(ctx)
}

func (h externalSourcesHost) InternalFleetAutonomyCallerOK(ctx context.Context, machine string, session string) bool {
	return h.s.internalFleetAutonomyCallerOK(ctx, machine, session)
}

func (h externalSourcesHost) IsGuest(ctx context.Context, machine string, session string) bool {
	return h.s.isGuest(ctx, machine, session)
}

func (h externalSourcesHost) IsPageRoutineConversation(ctx context.Context, machine string, session string) bool {
	return h.s.isPageRoutineConversation(ctx, machine, session)
}

func (h externalSourcesHost) KnownSpace(ctx context.Context, self string) (string, error) {
	return h.s.knownSpace(ctx, self)
}

// Leaders are the saved settings' Leaders.
func (h externalSourcesHost) Leaders(ctx context.Context) ([]string, bool) {
	saved, ok := h.s.savedSettings(ctx)
	return saved.Leaders, ok
}

// MainOn compares with the saved settings' Main and the machine their route runs it on.
func (h externalSourcesHost) MainOn(ctx context.Context, machine string, session string) bool {
	saved, ok := h.s.savedSettings(ctx)
	return ok && saved.Main == session && h.s.sameMachine(machine, h.s.effective(ctx, saved).mainRouteMachine())
}

// OwnerTurnTexts is the schedule's VerifiedOwnerTurnTexts (#21455).
func (h externalSourcesHost) OwnerTurnTexts(ctx context.Context, machine string, session string) ([]string, bool) {
	return h.s.schedule().VerifiedOwnerTurnTexts(ctx, machine, session)
}

// TodoTitle is the title of the to-do as it is now (Service.todoNow).
func (h externalSourcesHost) TodoTitle(id string) (string, bool) {
	t, ok := h.s.todoNow(id)
	return t.Title, ok
}

func (h externalSourcesHost) TodosChanged(ctx context.Context) { h.s.todosChanged(ctx) }

// ToolsNamed are the tools as prompts/mcp has them (toolsNamed), localized in the tool language.
func (h externalSourcesHost) ToolsNamed(ctx context.Context, names ...string) []proto.Tool {
	return localizedMCPTools(toolsNamed(names), h.s.toolLanguage(ctx))
}

// TrackTitle is the registered track's title (Service.trackEntryOf).
func (h externalSourcesHost) TrackTitle(ctx context.Context, slug string) (string, bool) {
	entry, ok := h.s.trackEntryOf(ctx, slug)
	return entry.Title, ok
}

func (h externalSourcesHost) WaitPreparedCard(ctx context.Context, ix proto.Interaction, op approvalops.Operation) (approvalops.Outcome, error) {
	return h.s.waitPreparedCard(ctx, ix, op)
}

func (h externalSourcesHost) WatchesChanged(ctx context.Context) { h.s.broadcastWatchesChanged(ctx) }

func (h externalSourcesHost) ExternalSourcesChanged() { h.s.inbox.invalidateHardRulePathState() }

// ExternalRoutingTargetLookup evaluates the exact same target liveness criteria as production
// Service.externalTargetBriefs (open non-ask to-dos and active non-ended directions) using strictly
// read-only snapshots. Unlike ensureTodosLoaded / directionsLocked, it never runs migrations,
// background sweeps, token syncs, or mutates in-memory service caches or Postgres rows.
func (h externalSourcesHost) ExternalRoutingTargetLookup(ctx context.Context, config assistantwire.ExternalRoutingConfiguration) (func(assistantwire.ExternalInboxTarget) (title, scope, status string, open bool), error) {
	raw, err := h.s.readOnlyExternalTargetBriefs(ctx, config)
	if err != nil {
		return nil, err
	}
	return func(target assistantwire.ExternalInboxTarget) (title, scope, status string, open bool) {
		b, exists := raw[target]
		return b.Title, b.Scope, b.Status, exists
	}, nil
}

func (s *Service) readOnlyExternalTargetBriefs(ctx context.Context, config assistantwire.ExternalRoutingConfiguration) (map[externalTarget]externalCandidateBrief, error) {
	out := map[externalTarget]externalCandidateBrief{}
	needDirections := false
	todoIDs := map[assistantwire.ExternalTargetID]struct{}{}
	for _, m := range config.Lookup.Matches {
		switch m.TargetKind {
		case assistantwire.ExternalTargetTodo:
			todoIDs[m.TargetID] = struct{}{}
		case assistantwire.ExternalTargetDirection:
			needDirections = true
		}
	}

	if len(todoIDs) > 0 {
		s.todos.mu.RLock()
		todosLoaded := s.todos.loaded
		memTodos := map[assistantwire.ExternalTargetID]Todo{}
		for id := range todoIDs {
			if t, ok := s.todos.todos[string(id)]; ok {
				memTodos[id] = copyTodoLocked(t)
			}
		}
		s.todos.mu.RUnlock()

		var tdb todoStore
		if !todosLoaded {
			tdb = s.todoDB()
		}
		for id := range todoIDs {
			var (
				t  Todo
				ok bool
			)
			if todosLoaded || tdb == nil {
				t, ok = memTodos[id]
			} else {
				row, err := tdb.GetTodo(ctx, string(id))
				if errors.Is(err, db.ErrTodoNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if row != nil {
					t = Todo{
						ID:         row.ID,
						Title:      row.Title,
						Notes:      row.Notes,
						DoneAt:     row.DoneAt,
						StartError: row.StartError,
						DoneBy:     row.DoneBy,
						DoneReason: row.DoneReason,
					}
					t.setPlan(*row)
					ok = true
				} else if mem, exists := memTodos[id]; exists {
					t, ok = mem, true
				}
			}
			if ok && taskOpen(t) && !isAskTodo(t.ID) {
				key := externalTarget{ID: id, Kind: assistantwire.ExternalTargetTodo}
				out[key] = externalCandidateBrief{
					externalTarget: key,
					Title:          cleanExternalText(t.Title, 120),
					Scope:          cleanExternalText(t.Notes, 180),
					Status:         "open",
				}
			}
		}
	}

	if !needDirections {
		return out, nil
	}

	var dirSnap map[string]*direction
	s.directions.mu.Lock()
	dirsLoaded := s.directions.loaded
	if dirsLoaded || s.store() == nil {
		dirSnap = make(map[string]*direction, len(s.directions.m))
		for k, v := range s.directions.m {
			if v != nil {
				cp := *v
				dirSnap[k] = &cp
			}
		}
	}
	s.directions.mu.Unlock()

	if !dirsLoaded && s.store() != nil {
		var m map[string]*direction
		if _, err := s.store().Setting(ctx, directionsKey, &m); err != nil {
			return nil, err
		}
		dirSnap = m
	}

	for _, m := range config.Lookup.Matches {
		if m.TargetKind != assistantwire.ExternalTargetDirection {
			continue
		}
		key := externalTarget{ID: m.TargetID, Kind: m.TargetKind}
		if d := dirSnap[string(m.TargetID)]; d != nil && d.EndedAt == nil {
			title := directionName(d, "", d.Project)
			if title == "" && d.Told != nil {
				title = d.Told.Title
			}
			out[key] = externalCandidateBrief{
				externalTarget: key,
				Title:          cleanExternalText(title, 120),
				Scope:          cleanExternalText(d.Notes, 180),
				Status:         "active",
			}
		}
	}
	return out, nil
}
