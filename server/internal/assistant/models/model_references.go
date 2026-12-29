package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// ModelReference is one exact model, launcher or provider reference. Key is the public setting path; Value is the
// complete binding, candidate or model-field value at that path. No provider credentials or connection fields are returned.
type ModelReference struct {
	Kind     string `json:"kind"`
	Key      string `json:"key"`
	Value    any    `json:"value"`
	Resolved bool   `json:"resolved,omitempty"` // matched through inheritance, an explicit alias, or device model normalization
	State    string `json:"state,omitempty"`    // effective, overridden, or saved for a runtime default
}

// ModelReferenceReport is the complete read-only inventory for one exact model, launcher or provider ID.
type ModelReferenceReport struct {
	Query      string           `json:"query"`
	References []ModelReference `json:"references"`
}

type sessionModelReference struct {
	MachineID string `json:"machine_id"`
	SessionID string `json:"session_id"`
	Status    string `json:"status,omitempty"`
	Launcher  string `json:"launcher,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

type modelReferenceMatcher struct{ query string }

func normalizedModelReferenceID(id string) string {
	return strings.ToLower(strings.TrimSpace(proto.TrimModelWindow(strings.TrimSpace(id))))
}

func referenceDeclaredModelMatch(match modelReferenceMatcher, raw string, declared modelReferenceDeclarations) bool {
	if match.model(raw) {
		return true
	}
	normalized := proto.NormalizeSessionModel(raw, declared.exact)
	if match.model(normalized) {
		return true
	}
	if resolved, ok := declared.aliases[normalizedModelReferenceID(normalized)]; ok && match.model(resolved) {
		return true
	}
	if normalized != "" {
		exact := normalizedModelReferenceID(normalized)
		for _, id := range declared.exact {
			if normalizedModelReferenceID(id) == exact {
				// An exact short-name declaration must not fall through to a different vendor-qualified declaration.
				return false
			}
		}
	}
	for _, id := range declared.exact {
		if proto.SameLauncherModel(normalized, id) && match.model(id) {
			return true
		}
	}
	return false
}

func (m modelReferenceMatcher) model(id string) bool {
	return normalizedModelReferenceID(id) != "" && normalizedModelReferenceID(id) == normalizedModelReferenceID(m.query)
}

func (m modelReferenceMatcher) launcher(name string) bool {
	return name != "" && strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(strings.TrimPrefix(m.query, "launcher.")))
}

func (m modelReferenceMatcher) provider(id string) bool {
	if id == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(id), strings.TrimSpace(m.query)) {
		return true
	}
	return !strings.HasPrefix(m.query, "launcher.") && strings.EqualFold(strings.TrimSpace(id), LauncherProvider(m.query))
}

func (m modelReferenceMatcher) binding(b assistantwire.ModelBinding) bool {
	return m.provider(b.Provider) || m.model(b.Model) || m.model(b.Orchestrator.Planner) || m.model(b.Orchestrator.Executor)
}

func (m modelReferenceMatcher) candidate(c TierCandidate) bool {
	return m.launcher(c.Launcher) || m.model(c.Model) || m.model(c.Orchestrator.Planner) || m.model(c.Orchestrator.Executor)
}

// ModelReferences finds every active independent model record, saved profile purpose and launcher field, saved and
// live collaboration-role candidate, managed launcher default, direction pin, conversation model pick and current
// device-session binding that exactly
// names query. A bare launcher name and its launcher.<name> provider ID are equivalent. Model IDs remain exact and are
// never substring-matched. Records left dormant by a namespace migration are not active references.
func (c *Component) ModelReferences(ctx context.Context, query string) (ModelReferenceReport, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return ModelReferenceReport{}, errors.New("give a model, launcher, or provider ID")
	}
	// Pin every inherited, scheduled-task, profile and rollback evaluation to saved launcher snapshots. Inheritance
	// snapshot mode also makes ApiConfig and picker reads non-connecting, including their deferred work.
	ctx = c.withInheritanceSnapshot(ctx)
	ctx = WithReadOnlyHealth(ctx)
	storedLaunchers, known := c.StoredLaunchersKnown(ctx)
	if !known {
		return ModelReferenceReport{}, errors.New("read managed launchers")
	}
	ctx = WithManagedSnapshot(ctx, storedLaunchers)
	match := modelReferenceMatcher{query: query}
	out := ModelReferenceReport{Query: query, References: []ModelReference{}}
	seen := map[string]bool{}
	addState := func(kind, key string, value any, resolved bool, state string) {
		if seen[key] {
			return
		}
		seen[key] = true
		out.References = append(out.References, ModelReference{Kind: kind, Key: key, Value: value, Resolved: resolved, State: state})
	}
	addResolved := func(kind, key string, value any, resolved bool) {
		addState(kind, key, value, resolved, "")
	}
	add := func(kind, key string, value any) {
		addResolved(kind, key, value, false)
	}

	store := c.host.Store()
	if store != nil {
		prefixStore, ok := store.(SettingsPrefixStore)
		if !ok {
			return ModelReferenceReport{}, errModelRecordEnumeration
		}
		raw, err := prefixStore.SettingsPrefix(ctx, ModelKeyPrefix)
		if err != nil {
			return ModelReferenceReport{}, err
		}
		for _, key := range slices.Sorted(maps.Keys(raw)) {
			id, ok := modelRecordKeyID(key)
			if !ok || key != ModelRecordKey(id) {
				continue
			}
			var record ModelRecord
			if err := json.Unmarshal(raw[key], &record); err != nil {
				return ModelReferenceReport{}, fmt.Errorf("read %s: %w", key, err)
			}
			matched, resolved, err := c.modelConfigReferenceMatch(ctx, id, record.Binding, match)
			if err != nil {
				return ModelReferenceReport{}, err
			}
			if matched {
				addResolved("model_config", ModelKey(id), record.Binding, resolved)
			}
			if record.Candidates != nil {
				for i, candidate := range record.Candidates.Custom {
					matched, resolved, err := c.modelConfigReferenceMatch(ctx, id, candidate, match)
					if err != nil {
						return ModelReferenceReport{}, err
					}
					if matched {
						addResolved("model_record_candidate", ModelKey(id)+fmt.Sprintf(".candidates.%d", i), candidate, resolved)
					}
				}
			}
			if record.Role != nil {
				for i, candidate := range record.Role.Fallbacks {
					if match.candidate(candidate) {
						add("supervision_fallback", ModelKey(id)+fmt.Sprintf(".role.fallbacks.%d", i), candidate)
					}
				}
			}
		}
	}

	catalog, err := c.loadRoleCatalog(ctx)
	if err != nil {
		return ModelReferenceReport{}, err
	}
	profiles := catalog.profiles
	for _, profile := range profiles.Profiles {
		for _, purpose := range slices.Sorted(maps.Keys(profile.Purposes)) {
			binding := profile.Purposes[purpose]
			matched, resolved, err := c.modelProfilePurposeReferenceMatch(ctx, purpose, profile.Purposes, profile.Launchers, storedLaunchers, binding, match)
			if err != nil {
				return ModelReferenceReport{}, err
			}
			if matched {
				addResolved("model_profile_purpose", "model_profiles."+profile.ID+".purposes."+purpose, binding, resolved)
			}
		}
		for _, launcher := range slices.Sorted(maps.Keys(profile.Launchers)) {
			models := profile.Launchers[launcher]
			for _, field := range LauncherModelFields(&models, nil) {
				if *field.Set == nil {
					continue
				}
				value := **field.Set
				if field.Name != "effort" && match.model(value) || match.launcher(launcher) {
					add("model_profile_launcher", "model_profiles."+profile.ID+".launchers."+launcher+"."+field.Name, value)
				}
			}
		}
		for _, tier := range slices.Sorted(maps.Keys(profile.Tiers)) {
			for i, candidate := range profile.Tiers[tier].List() {
				matched, resolved, err := modelTierCandidateReferenceMatch(candidate, match, profileLauncherSnapshot(storedLaunchers, profile.Launchers))
				if err != nil {
					return ModelReferenceReport{}, err
				}
				if matched {
					addResolved("model_profile_tier", fmt.Sprintf("model_profiles.%s.tiers.%s.candidates.%d", profile.ID, tier, i), candidate, resolved)
				}
			}
		}
	}

	var active *ModelProfile
	if c.collaborationRolesEnabled(ctx) {
		active, err = c.allRoles(ctx, catalog)
	} else {
		active = modelProfileByID(catalog.profiles, catalog.state.Active)
	}
	if err != nil {
		return ModelReferenceReport{}, err
	}
	if active != nil {
		for _, tier := range slices.Sorted(maps.Keys(active.Tiers)) {
			for i, candidate := range active.Tiers[tier].List() {
				matched, resolved, err := modelTierCandidateReferenceMatch(candidate, match, storedLaunchers)
				if err != nil {
					return ModelReferenceReport{}, err
				}
				if matched {
					addState("collaboration_role", fmt.Sprintf("model_profiles.tiers.%s.candidates.%d", tier, i), candidate, resolved, "effective")
				}
			}
		}
	}

	standalone := catalog.standalone
	standaloneState := "saved"
	if c.collaborationRolesEnabled(ctx) {
		standaloneState = "overridden"
		if catalog.state.Active == "" {
			standaloneState = "effective"
		}
	}
	for _, tier := range slices.Sorted(maps.Keys(standalone.Tiers)) {
		for i, candidate := range standalone.Tiers[tier].List() {
			matched, resolved, err := modelTierCandidateReferenceMatch(candidate, match, storedLaunchers)
			if err != nil {
				return ModelReferenceReport{}, err
			}
			if matched {
				addState("standalone_role", fmt.Sprintf("model_tiers.%s.candidates.%d", tier, i), candidate, resolved, standaloneState)
			}
		}
	}

	devices := c.host.DeviceList(ctx)
	machines := c.referenceMachines(ctx, devices)
	for _, machine := range machines {
		for _, launcher := range storedLaunchers {
			if !c.UsableOn(ctx, launcher, machine) {
				continue
			}
			var models LauncherModels
			for _, field := range LauncherModelFields(&models, &launcher.ManagedLauncher) {
				if field.Launcher == nil || *field.Launcher == "" {
					continue
				}
				value := *field.Launcher
				if field.Name != "effort" && match.model(value) || match.launcher(launcher.Name) {
					addState("launcher_default", "machines."+machine+".managed."+launcher.Name+"."+field.Name, value, false, c.referenceDefaultState(ctx, machine, launcher.Name, "managed", field.Name))
				}
			}
		}
	}

	pins, _, err := c.readDirectionPins(ctx)
	if err != nil {
		return ModelReferenceReport{}, err
	}
	for _, direction := range slices.Sorted(maps.Keys(pins)) {
		pin := pins[direction]
		if match.provider(pin.Provider) || match.model(pin.Model) {
			add("direction_pin", DirectionPinsKey+"."+direction, pin)
		}
	}

	picks, ok := c.ModelPicksSet()
	if !ok {
		return ModelReferenceReport{}, errors.New("read conversation model picks and active logical segments")
	}
	for _, session := range slices.Sorted(maps.Keys(picks)) {
		pick := picks[session]
		if match.launcher(pick.Launcher) || match.model(pick.Model) {
			add("conversation_pick", ModelPicksKey+"."+session, pick)
		}
	}

	for _, machine := range machines {
		// Copy first: filtering and launcher-model lookup can call back into the device layer and must not run under its lock.
		sessions, _ := c.host.NodeSessionsWhere(machine, func(*proto.Session) bool { return true })
		for _, session := range sessions {
			matched := match.launcher(session.Launcher) || match.model(session.Model)
			resolved := false
			if !matched {
				declared := c.referenceDeclaredModels(ctx, machine, session.Launcher)
				resolved = referenceDeclaredModelMatch(match, session.Model, declared)
			}
			if !matched && !resolved {
				continue
			}
			value := sessionModelReference{MachineID: machine, SessionID: session.SessionID, Status: session.Status,
				Launcher: session.Launcher, Model: session.Model, Effort: session.Effort}
			addResolved("session", "sessions."+machine+"."+session.SessionID, value, resolved)
		}
	}

	if err := c.addModelRecoveryReferences(ctx, catalog.state, match, add, addResolved, addState); err != nil {
		return ModelReferenceReport{}, err
	}

	slices.SortStableFunc(out.References, func(a, b ModelReference) int {
		if a.Key != b.Key {
			return strings.Compare(a.Key, b.Key)
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return out, nil
}
