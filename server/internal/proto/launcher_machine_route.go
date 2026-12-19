package proto

import (
	"errors"
	"net/url"
	"strings"
)

// LauncherMachineRoute replaces the transport of a managed CLI launcher for a single node.
// CredentialRef is a node-local alias, never a file path, command or secret supplied by the manager.
type LauncherMachineRoute struct {
	BaseURL                 string            `json:"base_url"`
	CredentialRef           string            `json:"credential_ref"`
	ModelPrefix             string            `json:"model_prefix,omitempty"`
	ModelMap                map[string]string `json:"model_map,omitempty"`
	DisableOneMillionSuffix *bool             `json:"disable_one_million_suffix,omitempty"`
}

const errLauncherRouteOrigin = "the gateway URL must be HTTPS (or HTTP for localhost, 127.0.0.1, or ::1), without credentials, a query or a fragment"

func isLoopbackRouteHost(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// LauncherRouteOrigin validates a credential destination and returns its normalized origin.
// Non-loopback destinations must use HTTPS; exact loopback hosts (127.0.0.1, ::1, localhost) may use HTTP or HTTPS.
func LauncherRouteOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") || strings.TrimSpace(raw) != raw {
		return "", errors.New(errLauncherRouteOrigin)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackRouteHost(u.Hostname()) {
			return "", errors.New(errLauncherRouteOrigin)
		}
	default:
		return "", errors.New(errLauncherRouteOrigin)
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

// IsLoopbackLauncherRoute reports whether raw is a valid launcher route URL targeting an exact loopback host.
func IsLoopbackLauncherRoute(raw string) bool {
	origin, err := LauncherRouteOrigin(raw)
	if err != nil {
		return false
	}
	u, err := url.Parse(origin)
	return err == nil && isLoopbackRouteHost(u.Hostname())
}

// Validate checks the reference and model spelling without including any supplied values in errors.
func (r LauncherMachineRoute) Validate() error {
	if _, err := LauncherRouteOrigin(r.BaseURL); err != nil {
		return err
	}
	if r.CredentialRef == "" || len(r.CredentialRef) > 64 {
		return errors.New("credential_ref must be a node-local alias")
	}
	for i := range len(r.CredentialRef) {
		c := r.CredentialRef[i]
		if !alnum(c) && (i == 0 || c != '-' && c != '_') {
			return errors.New("credential_ref must be a node-local alias")
		}
	}
	if r.ModelPrefix != "" && (!strings.HasSuffix(r.ModelPrefix, "/") || !ValidModelID(r.ModelPrefix+"model")) {
		return errors.New("model_prefix must be a valid model namespace ending in /")
	}
	for from, to := range r.ModelMap {
		if !ValidModelID(from) || !ValidModelID(to) || launcherRouteAlias(from) || launcherRouteAlias(to) || !strings.HasSuffix(from, OneMillionSuffix) && from != TrimModelWindow(from) {
			return errors.New("model_map must map concrete model IDs to concrete model IDs")
		}
		if r.ModelPrefix != "" && strings.HasPrefix(from, r.ModelPrefix) {
			return errors.New("model_map sources must use the original, unprefixed model IDs")
		}
		for _, target := range []string{to, TrimModelWindow(to), TrimModelWindow(to) + OneMillionSuffix} {
			if next, chained := r.ModelMap[target]; chained && next != to {
				return errors.New("model_map replacements cannot be remapped to a different ID")
			}
		}
	}
	return nil
}

func launcherRouteAlias(id string) bool {
	switch strings.ToLower(TrimModelWindow(id)) {
	case "", "default", "inherit", "opus", "opusplan", "sonnet", "haiku", "fable":
		return true
	}
	return false
}

// ModelID translates a launch-time model once. Exact replacements win over the prefix. A bare mapping also applies
// to the corresponding window-marked spelling; its value names the exact replacement, including any window marker.
func (r LauncherMachineRoute) ModelID(id string) string {
	if launcherRouteAlias(id) {
		return id
	}
	if to, ok := r.ModelMap[id]; ok {
		return to
	}
	if to, ok := r.ModelMap[TrimModelWindow(id)]; ok {
		return to
	}
	for _, to := range r.ModelMap {
		if to == id || TrimModelWindow(to) == TrimModelWindow(id) {
			return id
		}
	}
	if strings.HasPrefix(id, r.ModelPrefix) {
		return id
	}
	return r.ModelPrefix + id
}

// AllowsLauncherMachineRoute identifies the managed CLI paths that consume the node-local override.
// Direct Messages API providers (Kind == "api" with empty or "messages" API) also launch managed
// Claude Code on nodes, while Responses/Chat direct APIs are hub-only and never routed here.
// This local patch is shipped for POSIX nodes; the node refuses routes on an unsupported OS.
func (l ManagedLauncher) AllowsLauncherMachineRoute() bool {
	if l.Kind == "api" {
		return l.AgentType() == "claude" && (l.API == "" || l.API == "messages")
	}
	switch l.AgentType() {
	case "claude":
		return l.API == "" || l.API == "messages"
	case "codex":
		return l.API != "chat"
	default:
		return false
	}
}
