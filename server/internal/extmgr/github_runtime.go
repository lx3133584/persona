package extmgr

import (
	"slices"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/githubwire"
)

func githubHandoff(m *extension.Manifest) bool {
	return githubShape(m, false)
}

func githubShape(m *extension.Manifest, retired bool) bool {
	if m == nil || m.Runtime == nil || m.ID != githubwire.ID || !m.Runtime.SpeaksRPC() || m.Runtime.HTTP || m.Runtime.IsDeno() || m.Node != nil || len(m.Contributes) != 1 {
		return false
	}
	items := m.Connectors()
	if len(items) != 1 || items[0].ID != m.ID || items[0].SendsAsUser || len(items[0].WritePolicies) != 0 || len(items[0].ArchiveSources) != 0 {
		return false
	}
	allowed := extension.Permissions{GhLogin: true, Network: []string{"github.com", "api.github.com", "*.actions.githubusercontent.com"}}
	capabilities := []string{"actions", "catalog", "login", "machines", "recall", "status", "tools"}
	if retired {
		allowed.Network = append(allowed.Network, "avatars.githubusercontent.com")
		capabilities = []string{"actions", "archive", "catalog", "events", "inbox", "login", "machines", "options", "recall", "settle", "status", "threads", "tools"}
	}
	return allowed.Covers(m.Permissions) && m.Permissions.GhLogin && len(m.Secrets) == 0 && len(m.HostIntegrations) == 0 && len(m.Tools) == 0 && m.Auth == nil &&
		slices.Equal(slices.Sorted(slices.Values(items[0].Capabilities)), capabilities)
}

func retiredGitHubPackage(rec extension.Record, m *extension.Manifest, official func(extension.Record) bool) bool {
	return rec.ID == githubwire.ID && rec.Remote == nil && rec.VerifiedBuiltinPredecessor() &&
		githubShape(m, true) && rec.Granted.Covers(m.Permissions) && official(rec)
}

// An official handoff from before the inbox was retired still owns the
// login. Only the compiled repository connector may run in its place.
// Leave the installation and the normal package trust checks intact.
func githubRuntime(p *extension.Extension, official func(extension.Record) bool, builtin func(*extension.Extension) *extension.Extension) *extension.Extension {
	if p.Problem != "" || !retiredGitHubPackage(p.Record, p.Full, official) {
		return p
	}
	if back := builtin(p); back != nil && githubHandoff(back.Full) {
		return back
	}
	return p
}
