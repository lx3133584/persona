package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/agentcomm"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const standingAuthorizationsKey = "assistant.standing_authorizations"

var (
	errStandingConflict    = errors.New("standing authorizations changed; read the current revision and try again")
	errLaunchClaimMismatch = errors.New("planned launch target changed before dispatch")
)

// StandingAuthorization is a user-approved computer/directory grant or explicit message scope.
// Conditions are retained verbatim; only independently verified conditions permit automatic answers.
type StandingAuthorization struct {
	ID         string                    `json:"id"`
	MachineID  string                    `json:"machine_id"`
	Directory  string                    `json:"directory"`
	Actions    []string                  `json:"actions"`
	Conditions []string                  `json:"conditions"`
	Quote      string                    `json:"quote"`
	Source     string                    `json:"source"`
	GrantedAt  time.Time                 `json:"granted_at"`
	Reversible bool                      `json:"reversible"`
	Messages   *MessageAuthorization     `json:"messages,omitempty"`
	Identity   *proto.RepositoryIdentity `json:"identity,omitempty"`
}

// StandingAuthorizations keeps the revision and server-owned revoked scopes even after all grants are revoked.
type StandingAuthorizations struct {
	Revision       int64                     `json:"revision"`
	Authorizations []StandingAuthorization   `json:"authorizations"`
	RevokedScopes  []cardpolicy.RevokedScope `json:"revoked_scopes,omitempty"`
}

type standingCASStore interface {
	CompareSetting(context.Context, string, int64, any) (bool, error)
}

func (s *Service) standingAuthorizations(ctx context.Context) (StandingAuthorizations, error) {
	list := StandingAuthorizations{Authorizations: []StandingAuthorization{}}
	st := s.store()
	if st == nil {
		return list, nil
	}
	if _, err := st.Setting(ctx, standingAuthorizationsKey, &list); err != nil {
		return list, err
	}
	if list.Authorizations == nil {
		list.Authorizations = []StandingAuthorization{}
	}
	// Interpret the intermediate shape safely in this build while matching the normalized value used by CAS
	// comparisons. The migration rewrites durable JSON so older builds reject the grant instead of widening it.
	normalizeDelegationTargets(&list)
	return list, nil
}

func (s *Service) standingForDirectory(ctx context.Context, machine, cwd string) ([]StandingAuthorization, error) {
	list, err := s.standingAuthorizations(ctx)
	if err != nil {
		return nil, err
	}
	return s.standingForDirectoryFromList(ctx, list, machine, cwd)
}

func (s *Service) standingForDirectoryFromList(ctx context.Context, list StandingAuthorizations, machine, cwd string) ([]StandingAuthorization, error) {
	out := []StandingAuthorization{}
	if !path.IsAbs(cwd) || strings.Contains(cwd, "\\") {
		return out, nil
	}
	if !strings.Contains(cwd, "/../") && !strings.HasSuffix(cwd, "/..") {
		cwd = path.Clean(cwd)
	}
	for _, grant := range list.Authorizations {
		if grant.Messages != nil || grant.MachineID != machine {
			continue
		}
		if matches, err := s.standingScopeMatches(ctx, machine, grant.Directory, cwd); err != nil {
			return nil, err
		} else if matches {
			out = append(out, grant)
		}
	}
	return out, nil
}

func validStandingDirectory(dir string) bool { return cardpolicy.ValidStandingDirectory(dir) }

func checkStandingGrant(grant StandingAuthorization) error {
	if grant.Messages != nil {
		if err := checkMessageAuthorization(grant); err != nil {
			return err
		}
	}
	return cardpolicy.CheckStandingGrantFields(grant.Messages != nil, grant.MachineID, grant.Directory, grant.Actions, grant.Conditions, grant.Quote, grant.Source)
}

// prepareStandingChange never changes an existing grant in place. A changed scope gets a new identity and approval.
func normalizeDelegationTargets(list *StandingAuthorizations) {
	for i := range list.Authorizations {
		m := list.Authorizations[i].Messages
		if m != nil && m.Delegation != nil && m.Target == "" {
			messages := *m
			messages.Target = agentCommunicationLegacyTarget
			list.Authorizations[i].Messages = &messages
		}
	}
}

func grantEqualModuloIdentity(a, b StandingAuthorization) bool {
	a.Identity, b.Identity = nil, nil
	return reflect.DeepEqual(a, b)
}

func prepareStandingChange(before StandingAuthorizations, in StandingAuthorizations, now time.Time) (StandingAuthorizations, error) {
	out, _, err := prepareStandingChangeWith(before, in, now, false, nil, nil)
	return out, err
}

func prepareStandingChangeWith(before, in StandingAuthorizations, now time.Time, clearRevoked bool, removeRevoked []cardpolicy.RevokedScopeSelector, read func(machine, dir string) (proto.RepositoryIdentity, bool)) (StandingAuthorizations, []cardpolicy.RevokedScope, error) {
	if in.Revision != before.Revision {
		return StandingAuthorizations{}, nil, errStandingConflict
	}
	normalizeDelegationTargets(&before)
	if len(in.Authorizations) > 64 {
		return StandingAuthorizations{}, nil, errors.New("at most 64 standing authorizations are allowed")
	}
	baseRevoked, removedSelected := cardpolicy.PrepareStandingRevokedBase(before.RevokedScopes, clearRevoked, removeRevoked)
	out := StandingAuthorizations{Revision: before.Revision + 1, Authorizations: []StandingAuthorization{}, RevokedScopes: slices.Clone(baseRevoked)}
	seen := map[string]bool{}
	normalizeDelegationTargets(&in)
	var added, removed []StandingAuthorization
	for _, grant := range in.Authorizations {
		if err := checkStandingGrant(grant); err != nil {
			return StandingAuthorizations{}, nil, err
		}
		if grant.Conditions == nil {
			grant.Conditions = []string{}
		}
		if grant.ID == "" {
			if grant.Messages != nil && grant.Messages.Delegation != nil {
				if err := agentcomm.ValidDeadline(grant.Messages.Delegation.ExpiresAt, now); err != nil {
					return StandingAuthorizations{}, nil, err
				}
			}
			grant.ID, grant.GrantedAt, grant.Identity = "sa_"+randomHex(12), now.UTC(), nil
			if grant.Messages == nil {
				grant.Identity = cardpolicy.CaptureVerifiedIdentity(read, grant.MachineID, grant.Directory)
			}
			added = append(added, grant)
		} else if i := slices.IndexFunc(before.Authorizations, func(old StandingAuthorization) bool { return old.ID == grant.ID }); i < 0 || !grantEqualModuloIdentity(before.Authorizations[i], grant) {
			return StandingAuthorizations{}, nil, errors.New("existing grant IDs cannot be edited; remove the old grant and add a new one without an ID")
		} else {
			grant.Identity = before.Authorizations[i].Identity
		}
		if seen[grant.ID] {
			return StandingAuthorizations{}, nil, errors.New("duplicate authorization ID")
		}
		seen[grant.ID] = true
		out.Authorizations = append(out.Authorizations, grant)
	}
	for _, old := range before.Authorizations {
		if !seen[old.ID] {
			removed = append(removed, old)
		}
	}
	next, err := cardpolicy.ApplyStandingRevocations(baseRevoked, standingRevokedInputs(removed), standingRevokedInputs(added), standingRevokedInputs(out.Authorizations), read)
	if err != nil {
		return StandingAuthorizations{}, nil, err
	}
	out.RevokedScopes = next
	return out, removedSelected, nil
}

func (s *Service) saveStandingAuthorizations(ctx context.Context, expected int64, after StandingAuthorizations) error {
	st, ok := s.store().(standingCASStore)
	if !ok {
		return errors.New("standing authorizations need a persistent revision-aware database")
	}
	if updated, err := st.CompareSetting(ctx, standingAuthorizationsKey, expected, after); err != nil {
		return err
	} else if !updated {
		return errStandingConflict
	}
	return nil
}

func (s *Service) getStandingAuthorizations(ctx context.Context) (string, error) {
	list, err := s.standingAuthorizations(ctx)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(list)
	return string(raw), err
}

func standingAuthorizationCard(l i18n.Lang, removed, added []StandingAuthorization, names map[string]string) settings.CardDiffGroup {
	group := settings.CardDiffGroup{
		Title: i18n.T(l, "assistant-settings_tool.title_standing_authorizations"),
		Note:  i18n.T(l, "assistant-standing_authorizations.impact"),
	}
	show := func(grant StandingAuthorization) string {
		if grant.Messages != nil {
			return messageScopeText(l, *grant.Messages) + "\n" + grant.Quote
		}
		return i18n.T(l, "assistant-standing_authorizations.folder_grant", i18n.Args{
			"computer": names[grant.MachineID], "folder": grant.Directory,
			"actions": strings.Join(grant.Actions, ", "), "conditions": strings.Join(grant.Conditions, ", "),
			"quote": grant.Quote,
		})
	}
	for _, grant := range removed {
		group.Fields = append(group.Fields, settings.CardDiffField{Label: settings.DiffLabel(l, "removed"), Before: show(grant)})
	}
	for _, grant := range added {
		group.Fields = append(group.Fields, settings.CardDiffField{Label: settings.DiffLabel(l, "added"), Before: show(grant)})
	}
	if len(group.Fields) == 0 {
		group.Note += "\n" + i18n.T(l, "assistant-standing_authorizations.reordered")
	}
	return group
}

func standingGrantDiff(before, after []StandingAuthorization) ([]StandingAuthorization, []StandingAuthorization, []string) {
	return cardpolicy.StandingGrantDiff(before, after, func(g StandingAuthorization) string { return g.ID }, func(g StandingAuthorization) string { return g.MachineID })
}

func (s *Service) setStandingAuthorizations(ctx context.Context, value json.RawMessage) (*ownChange, error) {
	var wire struct {
		Revision            *int64                            `json:"revision"`
		Authorizations      *[]StandingAuthorization          `json:"authorizations"`
		ClearRevokedScopes  bool                              `json:"clear_revoked_scopes,omitempty"`
		RemoveRevokedScopes []cardpolicy.RevokedScopeSelector `json:"remove_revoked_scopes,omitempty"`
	}
	if err := json.Unmarshal(value, &wire); err != nil {
		return nil, err
	}
	if wire.Revision == nil || wire.Authorizations == nil {
		return nil, errors.New("value must contain revision and authorizations")
	}
	before, err := s.standingAuthorizations(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := s.store().(standingCASStore); !ok {
		return nil, errors.New("standing authorizations need a persistent revision-aware database")
	}
	after, removedSelected, err := prepareStandingChangeWith(before, StandingAuthorizations{Revision: *wire.Revision, Authorizations: *wire.Authorizations}, time.Now(), wire.ClearRevokedScopes, wire.RemoveRevokedScopes, newStandingIdentityReader(ctx, s))
	if err != nil {
		return nil, err
	}
	clearedRevoked := wire.ClearRevokedScopes && len(before.RevokedScopes) > 0
	if reflect.DeepEqual(before.Authorizations, after.Authorizations) && !clearedRevoked && len(removedSelected) == 0 {
		return &ownChange{summary: "Standing authorizations are unchanged."}, nil
	}
	oldJSON, _ := json.MarshalIndent(before, "", "  ")
	newJSON, _ := json.MarshalIndent(after, "", "  ")
	removed, added, machines := standingGrantDiff(before.Authorizations, after.Authorizations)
	names := s.machineApprovalNames(ctx, machines)
	cardGroup := func(l i18n.Lang) settings.CardDiffGroup {
		g := standingAuthorizationCard(l, removed, added, names)
		for _, desc := range cardpolicy.RevokedHistoryRemovalDescriptions(clearedRevoked, len(before.RevokedScopes), removedSelected) {
			g.Fields = append(g.Fields, settings.CardDiffField{Label: settings.DiffLabel(l, "removed"), Before: desc})
		}
		return g
	}
	return &ownChange{
		applyChecksProposal: true,
		decisionClass:       standingChangeDecisionClass(before.Authorizations, after.Authorizations),
		preview:             &settingChangePreview{before: settings.RedactJSONForPreview(oldJSON), after: settings.RedactJSONForPreview(newJSON)},
		proposalDigest:      settingProposalDigest(standingAuthorizationsKey, "set", string(oldJSON), string(newJSON)),
		cardDiff: func(l i18n.Lang) *settings.CardDiff {
			return settings.NewCardDiff(l, []settings.CardDiffGroup{cardGroup(l)})
		},
		cardText: func(l i18n.Lang) string {
			group := cardGroup(l)
			var msgScopes, fields [][2]string
			for _, grant := range added {
				if grant.Messages != nil {
					msgScopes = append(msgScopes, [2]string{messageScopeText(l, *grant.Messages), grant.Quote})
				}
			}
			for _, f := range group.Fields {
				fields = append(fields, [2]string{f.Label, f.Before})
			}
			return cardpolicy.StandingFormatCardLines(group.Title, group.Note, settings.DiffLabel(l, "added"), msgScopes, fields)
		}, apply: func(ctx context.Context) (string, error) {
			return s.applyStandingAuthorizationsChange(ctx, before, after, removed, added, wire.ClearRevokedScopes, wire.RemoveRevokedScopes)
		}}, nil
}

func (s *Service) applyStandingAuthorizationsChange(ctx context.Context, before, after StandingAuthorizations, removed, added []StandingAuthorization, clearRevoked bool, removeRevoked []cardpolicy.RevokedScopeSelector) (string, error) {
	applyRead := newStandingIdentityReader(ctx, s)
	s.standingMu.Lock()
	defer s.standingMu.Unlock()
	save, removedInputs := after, standingRevokedInputs(removed)
	save.Authorizations = slices.Clone(after.Authorizations)
	for i := range save.Authorizations {
		if g := &save.Authorizations[i]; g.Messages == nil && g.Identity == nil {
			g.Identity = cardpolicy.CarryForwardGrantIdentity(g.MachineID, g.Directory, removedInputs, applyRead)
		}
	}
	nextRevoked, err := cardpolicy.VerifyAndApplyStandingApproval(
		before.RevokedScopes, removedInputs, standingRevokedInputs(added),
		standingRevokedInputs(save.Authorizations), clearRevoked, removeRevoked, applyRead, approvalops.ErrStale,
	)
	if err != nil {
		return "", err
	}
	save.RevokedScopes = nextRevoked
	if err := s.saveStandingAuthorizations(ctx, before.Revision, save); errors.Is(err, errStandingConflict) {
		return "", fmt.Errorf("%w: %w", approvalops.ErrStale, err)
	} else if err != nil {
		return "", err
	}
	return s.getStandingAuthorizations(ctx)
}

func standingChangeDecisionClass(before, after []StandingAuthorization) proto.DecisionClass {
	class := proto.DecisionDirection
	for _, g := range after {
		if !slices.ContainsFunc(before, func(old StandingAuthorization) bool { return grantEqualModuloIdentity(old, g) }) {
			class = cardpolicy.StandingGrantDecisionClass(class, g.Messages != nil, g.Reversible, g.Actions)
		}
	}
	return class
}

func (s *Service) standingAuthorizationRoutes() {
	s.handle("GET /api/v1/assistant/standing-authorizations", func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, i18n.Err("assistant-standing_authorizations.full_access"))
			return
		}
		list, err := s.standingAuthorizations(r.Context())
		if s.store() == nil || err != nil {
			s.logf("standing authorizations: list: %v", err)
			apierr.Write(w, http.StatusServiceUnavailable, i18n.Err("http-status.unavailable"))
			return
		}
		apierr.WriteJSON(w, list)
	})
	s.handle("DELETE /api/v1/assistant/standing-authorizations/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, i18n.Err("assistant-standing_authorizations.full_access"))
			return
		}
		s.standingMu.Lock()
		defer s.standingMu.Unlock()
		before, err := s.standingAuthorizations(r.Context())
		if err != nil || s.store() == nil {
			s.logf("standing authorizations: read before revocation: %v", err)
			apierr.Write(w, http.StatusServiceUnavailable, i18n.Err("http-status.unavailable"))
			return
		}
		if i := slices.IndexFunc(before.Authorizations, func(grant StandingAuthorization) bool { return grant.ID == r.PathValue("id") }); i >= 0 {
			after := StandingAuthorizations{Revision: before.Revision + 1, Authorizations: slices.Delete(slices.Clone(before.Authorizations), i, i+1), RevokedScopes: cardpolicy.UpdateRevokedScopesWithSnapshots(before.RevokedScopes, standingRevokedInputs(before.Authorizations[i:i+1]), nil, newStandingIdentityReader(r.Context(), s))}
			if err := s.saveStandingAuthorizations(r.Context(), before.Revision, after); err != nil {
				s.logf("standing authorizations: revoke: %v", err)
				status, key := http.StatusServiceUnavailable, "http-status.unavailable"
				if errors.Is(err, errStandingConflict) {
					status, key = http.StatusConflict, "assistant-standing_authorizations.conflict"
				}
				apierr.Write(w, status, i18n.Err(key))
				return
			}
			before = after
		}
		apierr.WriteJSON(w, map[string]any{"ok": true, "revision": before.Revision})
	})
}

func standingRevokedInputs(gs []StandingAuthorization) (out []cardpolicy.RevokedScopeInput) {
	for _, g := range gs {
		if g.Messages == nil {
			out = append(out, cardpolicy.NewRevokedScopeInput(g.MachineID, g.Directory, g.Identity))
		}
	}
	return out
}
func newStandingIdentityReader(ctx context.Context, s *Service) func(machine, dir string) (proto.RepositoryIdentity, bool) {
	return cardpolicy.CachedIdentityReader(func(m, d string) (proto.RepositoryIdentity, bool) { return readStandingIdentity(ctx, s, m, d) })
}
func readStandingIdentity(ctx context.Context, s *Service, machine, dir string) (proto.RepositoryIdentity, bool) {
	var out proto.RepositoryIdentity
	if s.call(ctx, machine, "git.status", map[string]any{"cwd": dir, "identity_only": true}, &out) != nil || out.Version != 1 || !path.IsAbs(out.Cwd) {
		return proto.RepositoryIdentity{}, false
	}
	return out, true
}

// prepareStandingLaunchAttempt freezes the launch prompt with the standing authorizations in force and claims the
// target at that revision, so that one the owner revoked meanwhile is never handed to the Agent.
func (s *Service) prepareStandingLaunchAttempt(ctx context.Context, t *PlanTask, buildPrompt func(StandingAuthorizations) (string, error)) (string, error) {
	for range standingLaunchAttempts {
		list, err := s.standingAuthorizations(ctx)
		if err != nil {
			return "", fmt.Errorf("read standing authorizations: %w", err)
		}
		builtPrompt, err := buildPrompt(list)
		if err != nil || t.OwnerStarted && t.planID == "" {
			return builtPrompt, err
		}
		claimID, changed := "lc_"+randomHex(8), false
		if t.planID != "" {
			changed, err = s.claimPlanTaskWithStandingRevision(ctx, t.planID, t.planIndex, list.Revision, func(pt *PlanTask) error {
				if (t.TodoID != "" && pt.TodoID != t.TodoID) || pt.StandingHoldPlanID != "" || (pt.run != nil && t.run != nil && *pt.run != *t.run) {
					return errLaunchClaimMismatch
				}
				pt.Machine, pt.Cwd, pt.Repo, pt.WorkspaceResolved, pt.LaunchClaimID = t.Machine, t.Cwd, t.Repo, t.WorkspaceResolved, claimID
				return nil
			})
		}
		if t.planID == "" || (errors.Is(err, errPlanNotFound) && list.Revision == 0) {
			s.standingMu.Lock()
			cur, rerr := s.standingAuthorizations(ctx)
			s.standingMu.Unlock()
			if rerr != nil {
				return "", fmt.Errorf("read standing authorizations: %w", rerr)
			}
			if changed, err = true, nil; cur.Revision != list.Revision {
				continue
			}
		}
		switch {
		case errors.Is(err, db.ErrSettingRevisionConflict):
			continue
		case err != nil:
			return "", err
		case !changed:
			return "", errLaunchClaimMismatch
		}
		t.LaunchClaimID = claimID
		return builtPrompt, nil
	}
	return "", errors.New("standing authorizations kept changing while the Agent was starting; retry the start")
}

// standingLaunchAttempts bounds the rebuilds of one launch prompt while the standing authorizations change under it.
const standingLaunchAttempts = 5
