package devices

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// LauncherSubscription is the subscription account a launcher without a gateway of its own runs on, as GET
// /api/v1/usage/windows lists it now: read on machine and current, with only the windows that count for a launcher as a
// whole (the plan's own, or the per-model pool with the most room). provider is what the launcher runs. false when no
// account or more than one could be meant: a number is never guessed, and a provider the owner hid from the usage bars
// has none. The quota of a launcher (docs/integrations/launchers.md "Quota") takes its weekly number from it.
func (d *Devices) LauncherSubscription(ctx context.Context, machine, launcher, provider string) (proto.UsageAccount, bool) {
	now := time.Now()
	name := ""
	if m := d.machineByID(machine); m != nil {
		name = m.cfg.Name
	}
	accounts := hideUsageProviders(d.usageAccounts(ctx, now), d.usageGW.config().HiddenProviders)
	return launcherSubscription(publicUsageAccounts(reconcileAntigravityUsage(accounts, now), now), machine, name, launcher, provider, now)
}

// launcherSubscription picks the account by the launchers its readings name on the machine, else the machine's only
// account of the provider. An Antigravity profile (agy@<id>), and agy beside one, is only ever matched by name.
func launcherSubscription(accounts []proto.UsageAccount, machine, machineName, launcher, provider string, now time.Time) (proto.UsageAccount, bool) {
	provider = canonicalUsageProvider(provider)
	if provider == "antigravity-desktop" {
		provider = antigravityUsageProvider
	}
	if !slices.Contains([]string{"codex", "claude", antigravityUsageProvider}, provider) {
		return proto.UsageAccount{}, false
	}
	var live []proto.UsageAccount
	profiles := false
	for _, a := range accounts {
		if !a.Local || a.Stale || a.StaleAt != nil && !now.Before(*a.StaleAt) || canonicalUsageProvider(a.Provider) != provider {
			continue
		}
		live = append(live, a)
		profiles = profiles || slices.ContainsFunc(a.MachineLaunchers[machine], func(l string) bool { return strings.HasPrefix(l, "agy@") })
	}
	matched := slices.DeleteFunc(slices.Clone(live), func(a proto.UsageAccount) bool {
		return !slices.Contains(a.MachineLaunchers[machine], launcher)
	})
	byName := provider == antigravityUsageProvider && (strings.HasPrefix(launcher, "agy@") || launcher == "agy" && profiles)
	if len(matched) == 0 && !byName {
		matched = slices.DeleteFunc(live, func(a proto.UsageAccount) bool {
			return machineName != "" && len(a.Machines) > 0 && !slices.Contains(a.Machines, machineName)
		})
	}
	if len(matched) != 1 {
		return proto.UsageAccount{}, false
	}
	account := matched[0]
	at := tightestWindow(account.Windows, now)
	if at < 0 {
		return proto.UsageAccount{}, false
	}
	pool := strings.TrimSpace(account.Windows[at].Model)
	account.Windows = slices.DeleteFunc(slices.Clone(account.Windows), func(w proto.UsageWindow) bool {
		return !strings.EqualFold(strings.TrimSpace(w.Model), pool) || w.ResetsAt != nil && !w.ResetsAt.After(now)
	})
	return account, true
}
