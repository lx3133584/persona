package models

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// modelConfigReferenceMatch checks the stored binding first, then its inherited binding and explicitly declared
// aliases. The second return value marks a resolution hit; an exact stored hit always wins.
func (c *Component) modelConfigReferenceMatch(ctx context.Context, purpose string, binding assistantwire.ModelBinding, match modelReferenceMatcher) (bool, bool, error) {
	if match.binding(binding) {
		return true, false, nil
	}
	resolved := binding
	if purpose != "" {
		effective, err := c.ResolveModelRecord(ctx, purpose, &ModelRecord{Binding: binding})
		switch {
		case err == nil:
			resolved = effective
			if match.binding(resolved) {
				return true, true, nil
			}
		case errors.Is(err, ErrModelPurposeNotFound):
			// A retained record can outlive its purpose; its stored value is still useful without resolution.
		default:
			return false, false, err
		}
	}
	if c.modelAliasReferenceMatch(ctx, resolved, match) {
		return true, true, nil
	}
	return false, false, nil
}

func (c *Component) modelAliasReferenceMatch(ctx context.Context, binding assistantwire.ModelBinding, match modelReferenceMatcher) bool {
	return modelAliasReferenceMatchWithLaunchers(binding, match, c.StoredLaunchers(ctx))
}

func modelAliasReferenceMatchWithLaunchers(binding assistantwire.ModelBinding, match modelReferenceMatcher, stored []StoredLauncher) bool {
	name, ok := strings.CutPrefix(binding.Provider, "launcher.")
	if !ok {
		return false
	}
	for _, launcher := range stored {
		if launcher.Name != name || launcher.Kind != "api" && !MessagesAPI(launcher.API) {
			continue
		}
		// Match ApiConfig's launcher/messages branch, including its default model. Alias parsing is case-insensitive and
		// ignores the long-context marker, always against this exact current/profile/rollback launcher overlay.
		target, err := resolveAPITierAlias(launcher, cmp.Or(binding.Model, launcher.Model))
		return err == nil && target != "" && match.model(target)
	}
	return false
}

type modelReferenceDeclarations struct {
	exact   []string
	aliases map[string]string
}

func (c *Component) referenceDeclaredModels(ctx context.Context, machine, launcher string) modelReferenceDeclarations {
	out := modelReferenceDeclarations{aliases: map[string]string{}}
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out.exact = append(out.exact, id)
		}
	}
	alias := func(from, resolved string) {
		from, resolved = strings.TrimSpace(from), strings.TrimSpace(resolved)
		if from == "" || resolved == "" {
			return
		}
		add(from)
		add(resolved)
		out.aliases[normalizedModelReferenceID(from)] = resolved
	}
	for _, row := range c.cachedLauncherModelRows(ctx, machine, launcher) {
		resolved := cmp.Or(row.Resolved, row.ID)
		alias(row.ID, resolved)
		for _, id := range row.Aliases {
			alias(id, resolved)
		}
	}
	// Machine-only configuration is a declaration too, even when no managed or cached row exists.
	for _, configured := range c.host.Hello(ctx).Models.Launchers[machine] {
		if configured.Name == launcher {
			add(configured.Model)
		}
	}
	for _, managed := range c.StoredLaunchers(ctx) {
		if managed.Name != launcher {
			continue
		}
		for _, id := range []string{managed.Model, managed.SmallModel, managed.SubagentModel, managed.OpusModel, managed.SonnetModel, managed.HaikuModel, managed.FableModel} {
			add(id)
		}
		for _, model := range managed.Models {
			add(model.ID)
		}
	}
	for _, m := range c.referenceZshrcLaunchers(ctx) {
		if m.MachineID != machine {
			continue
		}
		for _, l := range m.Launchers {
			if l.Name == launcher {
				add(l.Model)
			}
		}
	}
	return out
}

func modelTierCandidateReferenceMatch(candidate TierCandidate, match modelReferenceMatcher, stored []StoredLauncher) (bool, bool, error) {
	if match.candidate(candidate) {
		return true, false, nil
	}
	binding := bindingForTierCandidate(candidate)
	if match.binding(binding) {
		return true, false, nil
	}
	resolved := modelAliasReferenceMatchWithLaunchers(binding, match, stored)
	return resolved, resolved, nil
}

func (c *Component) modelProfilePurposeReferenceMatch(ctx context.Context, purpose string, purposes map[string]assistantwire.ModelBinding, launchers map[string]LauncherModels, stored []StoredLauncher, binding assistantwire.ModelBinding, match modelReferenceMatcher) (bool, bool, error) {
	if match.binding(binding) {
		return true, false, nil
	}
	snapshot := profileLauncherSnapshot(stored, launchers)
	evaluator := c.modelEvaluator(WithManagedSnapshot(WithSettingsMemo(ctx), snapshot)).prospective(purposes, snapshot)
	definition, err := evaluator.definition(purpose)
	if err != nil {
		if errors.Is(err, ErrModelPurposeNotFound) {
			return c.modelConfigReferenceMatch(ctx, "", binding, match)
		}
		return false, false, err
	}
	result, err := evaluator.evaluate(definition, nil, nil)
	if err != nil {
		return false, false, err
	}
	if match.binding(result.effective) {
		return true, true, nil
	}
	if modelAliasReferenceMatchWithLaunchers(result.effective, match, snapshot) {
		return true, true, nil
	}
	return false, false, nil
}
