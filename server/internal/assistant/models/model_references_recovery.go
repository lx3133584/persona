package models

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

type runtimeDefaultReference struct {
	Source  string                     `json:"source"`
	Binding assistantwire.ModelBinding `json:"binding"`
}

// purposeFallbacksReadOnly reads one exact fallback snapshot and propagates storage failures instead of turning them
// into an empty list.
func (c *Component) purposeFallbacksReadOnly(ctx context.Context) (map[string][]assistantwire.PurposeFallbackBinding, error) {
	st := c.host.Store()
	if st == nil {
		return nil, nil
	}
	saved := map[string][]assistantwire.PurposeFallbackBinding{}
	if _, err := MemoSetting(ctx, st, PurposeFallbacksKey, &saved); err != nil {
		return nil, err
	}
	return saved, nil
}

// addModelRecoveryReferences enumerates configured fallbacks, unmanaged defaults, baselines and rollback images.
// It reads model fields only; no connection secret or full role record is returned.
func (c *Component) addModelRecoveryReferences(ctx context.Context, state ModelProfileState, match modelReferenceMatcher, add func(string, string, any), addResolved func(string, string, any, bool), addState func(string, string, any, bool, string)) error {
	fallbacks, err := c.purposeFallbacksReadOnly(ctx)
	if err != nil {
		return err
	}
	for _, purpose := range slices.Sorted(maps.Keys(fallbacks)) {
		for i, fallback := range fallbacks[purpose] {
			binding := assistantwire.ModelBinding{Provider: fallback.Provider, Model: fallback.Model, Effort: fallback.Effort}
			matched, resolved, err := c.modelConfigReferenceMatch(ctx, "", binding, match)
			if err != nil {
				return err
			}
			if matched {
				addResolved("purpose_fallback", PurposeFallbacksKey+"."+purpose+fmt.Sprintf(".candidates.%d", i), binding, resolved)
			}
		}
	}
	for i, name := range CleanLimitFallbacks(c.host.Settings(ctx).limitFallbacks) {
		binding := assistantwire.ModelBinding{Provider: LauncherProvider(name)}
		if match.binding(binding) {
			add("limit_fallback", fmt.Sprintf("assistant.limit_fallbacks.candidates.%d", i), binding)
		}
	}
	recovery := c.host.Hello(ctx).Models.LauncherRecovery
	for _, machine := range slices.Sorted(maps.Keys(recovery)) {
		for _, primary := range slices.Sorted(maps.Keys(recovery[machine].Fallbacks)) {
			if match.launcher(primary) {
				add("machine_recovery_primary", "machines."+machine+".launcher_recovery."+primary+".primary", assistantwire.ModelBinding{Provider: LauncherProvider(primary)})
			}
			for i, name := range recovery[machine].Fallbacks[primary] {
				binding := assistantwire.ModelBinding{Provider: LauncherProvider(name)}
				if match.binding(binding) {
					add("machine_recovery", "machines."+machine+".launcher_recovery."+primary+fmt.Sprintf(".candidates.%d", i), binding)
				}
			}
		}
	}

	configured := c.host.Hello(ctx).Models.Launchers
	for _, machine := range slices.Sorted(maps.Keys(configured)) {
		for _, launcher := range configured[machine] {
			c.addUnmanagedLauncherReferences(ctx, match, addState, "machines."+machine+".launchers.", launcher.Launcher, "effective")
		}
	}
	for _, snapshot := range c.referenceZshrcLaunchers(ctx) {
		for _, launcher := range snapshot.Launchers {
			if launcher.Source == "agy" || launcher.BuiltinCompanion {
				continue
			}
			c.addUnmanagedLauncherReferences(ctx, match, addState, "machines."+snapshot.MachineID+".zshrc.", launcher, c.referenceDefaultState(ctx, snapshot.MachineID, launcher.Name, "zshrc", "model"))
		}
	}

	evaluator := c.modelEvaluator(ctx)
	for _, purpose := range []string{"assistant", PurposeMain, "kb", PurposeReviewCode, PurposeReviewPlan} {
		definition, err := c.ModelPurposeDef(ctx, purpose)
		if err != nil {
			return err
		}
		binding, source, err := evaluator.baseline(definition, []string{purpose})
		if err != nil {
			return err
		}
		if match.binding(binding) {
			add("runtime_default", "runtime_defaults."+purpose, runtimeDefaultReference{Source: source, Binding: binding})
		}
	}

	for _, id := range []string{"legacy.ai", "legacy.triage", "legacy.judge", "legacy.kb"} {
		config := c.legacyModelConfig(ctx, id)
		if config.BaseURL == "" {
			continue
		}
		binding := assistantwire.ModelBinding{Provider: id, Model: config.Model, Effort: config.ReasoningEffort}
		if match.binding(binding) {
			add("legacy_default", "legacy_defaults."+id, runtimeDefaultReference{Source: "legacy_config", Binding: binding})
		}
	}

	stored := c.StoredLaunchers(ctx)
	stack := state.RollbackStack()
	for i, image := range stack {
		id := rollbackEntryID(image)
		composed := composeRollbackImage(stack, i)
		for _, purpose := range slices.Sorted(maps.Keys(image.Purposes)) {
			binding := image.Purposes[purpose]
			matched, resolved, err := c.modelProfilePurposeReferenceMatch(ctx, purpose, composed.Purposes, composed.Launchers, stored, binding, match)
			if err != nil {
				return err
			}
			if matched {
				addResolved("model_profile_rollback", "model_profiles.rollback."+id+".purposes."+purpose, binding, resolved)
			}
		}
		for _, launcher := range slices.Sorted(maps.Keys(image.Launchers)) {
			models := image.Launchers[launcher]
			for _, field := range LauncherModelFields(&models, nil) {
				if *field.Set == nil {
					continue
				}
				value := **field.Set
				if field.Name != "effort" && match.model(value) || match.launcher(launcher) {
					add("model_profile_rollback", "model_profiles.rollback."+id+".launchers."+launcher+"."+field.Name, value)
				}
			}
		}
	}
	return nil
}

func (c *Component) addUnmanagedLauncherReferences(ctx context.Context, match modelReferenceMatcher, addState func(string, string, any, bool, string), prefix string, launcher proto.Launcher, state string) {
	if launcher.Model == "" {
		return
	}
	if match.model(launcher.Model) || match.launcher(launcher.Name) {
		addState("runtime_launcher_default", prefix+launcher.Name+".model", launcher.Model, false, state)
	}
}

// referenceDefaultState mirrors runLauncherDefaultModel's configured > managed > shell precedence. Managed fields are
// global, so their single reference is overridden only when every known machine shadows that same field; shell rows are
// judged on their own machine. Secondary model fields are never compared with the main model.
func (c *Component) referenceMachines(ctx context.Context, devices []assistantwire.Device) []string {
	seen := map[string]bool{}
	var machines []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			machines = append(machines, id)
		}
	}
	add(c.host.Settings(ctx).machineID)
	for _, device := range devices {
		add(device.ID)
	}
	for machine := range c.host.Hello(ctx).Models.Launchers {
		add(machine)
	}
	snapshots, _ := c.ZshrcLaunchersLastSeen(ctx, devices...)
	for _, snapshot := range snapshots {
		add(snapshot.MachineID)
	}
	slices.Sort(machines)
	return machines
}

func (c *Component) referenceDefaultState(ctx context.Context, machine, name, source, field string) string {
	configured := c.host.Hello(ctx).Models.Launchers
	shadowedByMachineConfig := func(machine string) bool {
		if field != "model" {
			return false
		}
		for _, launcher := range configured[machine] {
			if launcher.Name == name && launcher.Model != "" {
				return true
			}
		}
		return false
	}
	if source == "zshrc" {
		if shadowedByMachineConfig(machine) {
			return "overridden"
		}
		for _, launcher := range c.StoredLaunchers(ctx) {
			if launcher.Name != name {
				continue
			}
			var models LauncherModels
			for _, f := range LauncherModelFields(&models, &launcher.ManagedLauncher) {
				if f.Name == field && f.Launcher != nil && *f.Launcher != "" {
					return "overridden"
				}
			}
		}
		return "effective"
	}
	if machine != "" && shadowedByMachineConfig(machine) {
		return "overridden"
	}
	return "effective"
}

// referenceZshrcLaunchers returns only the warm or persisted shell snapshot. A live inventory refresh is never started.
func (c *Component) referenceZshrcLaunchers(ctx context.Context) []ZshrcLaunchers {
	snapshot, _ := c.ZshrcLaunchersLastSeen(ctx)
	return snapshot
}
