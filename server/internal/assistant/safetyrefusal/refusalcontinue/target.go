package refusalcontinue

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/usagelimit"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// Executions is what the model declarations answer (*models.Component), for picking a model of another vendor.
type Executions interface {
	ExecDecl(ctx context.Context) models.ExecDecl
	StoredLaunchers(ctx context.Context) []models.StoredLauncher
	// AskLauncherModels asks machine what launcher name offers, and keeps the answer for the ones below.
	AskLauncherModels(ctx context.Context, machine, name string, refresh bool) (proto.LauncherModels, error)
	ResolveConcreteModelAndEffortOn(ctx context.Context, machine string, effective assistantwire.ModelBinding, supportsEffort bool, stored []models.StoredLauncher) (model, effort string)
	LauncherUnusable(ctx context.Context, machine, launcher string) (models.LauncherHealth, bool)
	ModelCapacityCooldown(ctx context.Context, machine, launcher, scope, model string, now time.Time) (time.Time, bool)
	ModelQuotaUnavailable(ctx context.Context, machine, launcher, model string) (models.LauncherHealth, bool)
}

var _ Executions = (*models.Component)(nil)

// refusing is the model family the refusals this package answers come from.
const refusing = "claude"

// askFor bounds the question to a computer what a launcher of its runs.
const askFor = 15 * time.Second

// pick is the first launcher the owner saved as a backup that can take over from now on the same computer: it runs a
// model known to be of another family, at no lower an effort, in the same permission mode and with the same supervision,
// and nothing speaks against it at the moment. What cannot be told of one passes it over, so none may be left.
func (r run) pick(ctx context.Context, now models.ConversationExecution, supervised bool) (models.ConversationExecution, bool) {
	x := r.h.Executions()
	stored := x.StoredLaunchers(ctx)
	level := now.Effort
	if level == "" || level == "auto" {
		r.ask(ctx, x, now.Machine, now.Launcher)
		_, level = x.ResolveConcreteModelAndEffortOn(ctx, now.Machine, assistantwire.ModelBinding{Provider: launcherProvider + now.Launcher, Model: now.Model}, true, stored)
	}
	names, on := r.h.Backups(ctx)
	for _, name := range names {
		if !on || name == now.Launcher || proto.IsExternalLauncher(name) {
			continue
		}
		r.ask(ctx, x, now.Machine, name)
		to, why := r.candidate(ctx, x, stored, name, level, now)
		if why == "" {
			if err := r.h.Takes(ctx, to.Machine, to.Launcher, to.PermissionMode, supervised); err != nil {
				why = err.Error()
			}
		}
		if why == "" {
			return to, true
		}
		r.h.Logf("refusal continue %s/%s: %s passed over: %s", r.machine, r.session, name, why)
	}
	return models.ConversationExecution{}, false
}

// launcherProvider starts the provider of a model binding that names a launcher.
const launcherProvider = "launcher."

// ask has machine say what launcher name runs: until someone does, a manager that just started knows only what is saved
// of it. Without an answer that is what counts.
func (r run) ask(ctx context.Context, x Executions, machine, name string) {
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	if _, err := x.AskLauncherModels(ctx, machine, name, false); err != nil {
		r.h.Logf("refusal continue %s/%s: what %s runs could not be read: %v", r.machine, r.session, name, err)
	}
}

func (r run) candidate(ctx context.Context, x Executions, stored []models.StoredLauncher, name, level string, now models.ConversationExecution) (to models.ConversationExecution, why string) {
	decl := x.ExecDecl(ctx)
	alias, ok := decl.Alias(name)
	if !ok {
		return to, "nothing declares what it runs"
	}
	model, _ := x.ResolveConcreteModelAndEffortOn(ctx, now.Machine, assistantwire.ModelBinding{Provider: launcherProvider + name, Model: alias.Spec.Model}, false, stored)
	if model == "" {
		return to, "its model is not known"
	}
	spec := proto.ExecutionSpec{Runtime: alias.Spec.Runtime, Channel: alias.Spec.Channel, Model: model}
	verdict, ok := atLeast(decl, spec, now.Machine, level)
	if !ok {
		return to, "it does not run at " + level + " effort or above"
	}
	// A launcher's name and its runtime say nothing here: what counts is the model asked for and the one that goes out.
	for _, id := range []string{model, verdict.Spec.Model, verdict.WireModel} {
		if family := usagelimit.ModelVendorFamily(id); family == "" || family == refusing {
			return to, "its model is not known to be another vendor's"
		}
	}
	if health, bad := x.LauncherUnusable(ctx, now.Machine, name); bad {
		return to, "it is " + strings.TrimSpace(health.State+" "+health.Kind)
	}
	if _, cooling := x.ModelCapacityCooldown(ctx, now.Machine, name, "", model, r.now); cooling {
		return to, "its model has no capacity"
	}
	if _, out := x.ModelQuotaUnavailable(ctx, now.Machine, name, model); out {
		return to, "its model's quota is used up"
	}
	return models.ConversationExecution{Machine: now.Machine, Runtime: spec.Runtime, Channel: spec.Channel, Launcher: name,
		Model: verdict.Spec.Model, Effort: verdict.Spec.Effort, PermissionMode: now.PermissionMode}, ""
}

// atLeast is the verdict of spec on machine at the weakest effort, level or above, that it runs at as asked for. A level
// that is not known has none.
func atLeast(decl models.ExecDecl, spec proto.ExecutionSpec, machine, level string) (models.ExecVerdict, bool) {
	from := slices.Index(proto.EffortWords, level)
	if from < 0 {
		return models.ExecVerdict{}, false
	}
	for _, spec.Effort = range proto.EffortWords[from:] {
		if v := decl.Resolve(spec, machine); !v.Blocked() && !slices.ContainsFunc(v.Reasons, unequal) {
			return v, true
		}
	}
	return models.ExecVerdict{}, false
}

// unequal: with this said of it, an execution is not known to do what the one before it did.
func unequal(r models.ExecReason) bool {
	switch r.Code {
	case proto.ReasonEffortClamped, proto.ReasonEffortIgnored, proto.ReasonModelUnlisted, proto.ReasonBridgedExperimental:
		return true
	}
	return false
}
