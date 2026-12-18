package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/node/netdiag"
	"github.com/nwverse/persona/server/internal/proto"
)

func init() {
	nodeRPC("launchers.machine_route.check", (*Node).checkManagedLauncherRouteRPC)
}

type machineRouteCheckParams struct {
	Name string `json:"name"`
}

// Preflight for an explicitly routed launch; older nodes refuse the method.
func (n *Node) checkManagedLauncherRouteRPC(ctx context.Context, p machineRouteCheckParams) (map[string]any, error) {
	l, err := n.readyManagedLauncher(ctx, p.Name)
	if err != nil {
		return nil, err
	}
	if !l.MachineRouteRequired || l.Route == nil {
		return nil, errors.New("this node has not received the required launcher route")
	}
	return map[string]any{"rev": l.Rev}, nil
}

const (
	launcherCredentialsEnv      = "PERSONA_LAUNCHER_CREDENTIALS"
	machineRouteLoopbackNoProxy = "127.0.0.1,localhost,::1"
)

// The node operator authorizes where a local key may go; the manager cannot supply a path or run a helper.
type localLauncherCredential struct {
	Origin        string `json:"origin"`
	File          string `json:"file"`
	CodexProvider string `json:"codex_provider,omitempty"`
}

func (n *Node) resolveMachineLauncher(l proto.ManagedLauncher, r proto.LauncherMachineRoute) (proto.ManagedLauncher, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return l, errors.New("machine launcher routes are not supported on this node platform")
	}
	if err := r.Validate(); err != nil || !l.AllowsLauncherMachineRoute() {
		return l, errors.New("invalid machine launcher route")
	}
	var refs map[string]localLauncherCredential
	if err := json.Unmarshal([]byte(os.Getenv(launcherCredentialsEnv)), &refs); err != nil {
		return l, errors.New("configure launcher credential references in the node service")
	}
	ref, ok := refs[r.CredentialRef]
	origin, err := proto.LauncherRouteOrigin(r.BaseURL)
	if err != nil || !ok || ref.Origin != origin {
		return l, errors.New("the node has no launcher credential authorized for this gateway origin")
	}
	l.BaseURL, l.APIKey, l.Auth = r.BaseURL, "", "bearer"
	if settingsArg(l.Args) != "" || l.AgentType() == "codex" && (codexChoosesProvider(l.Args) || codexOnRemote(l.Args)) {
		return l, errors.New("the managed launcher cannot override its own settings, provider, or remote host on a machine route")
	}
	// The previous gateway's arbitrary environment, proxy, and headers can overwrite routing or carry its credentials.
	l.Headers, l.Env, l.Proxy, l.NoProxy, l.HasHeaders, l.HasEnv = "", "", "", "", false, false
	if proto.IsLoopbackLauncherRoute(r.BaseURL) {
		// Ensure loopback routes bypass global HTTP(S)/ALL_PROXY while still merging inherited NO_PROXY entries.
		l.NoProxy = machineRouteLoopbackNoProxy
	}
	if l.AgentType() == "codex" {
		l.RouteCodexProvider = ref.CodexProvider
		if !codexBareKey(ref.CodexProvider) || ref.CodexProvider == "openai" {
			return l, errors.New("the node credential reference needs a named local Codex provider")
		}
		l.RouteCodexHome = n.codexHome()
		if err := checkMachineCodexProvider(l.Args, l.RouteCodexHome, l.RouteCodexHome, n.home, ref.CodexProvider, l.LaunchBaseURL()); err != nil {
			return l, err
		}
	} else {
		key, err := readLauncherCredential(proto.ExpandHome(ref.File, n.home))
		if err != nil {
			return l, err
		}
		l.APIKey = key
	}
	if l.Route != nil {
		return l, nil // only refresh the credential on an already projected launcher
	}
	l.Route = &r
	if r.DisableOneMillionSuffix != nil {
		l.DisableOneMillionSuffix = *r.DisableOneMillionSuffix
	}
	for _, v := range []*string{&l.Model, &l.SmallModel, &l.SubagentModel, &l.CustomModel, &l.OpusModel, &l.SonnetModel, &l.HaikuModel, &l.FableModel} {
		*v = r.ModelID(*v)
		if *v != "" && !proto.ValidModelID(*v) {
			return l, errors.New("invalid routed launcher model")
		}
	}
	l.Models = slices.Clone(l.Models)
	for i := range l.Models {
		l.Models[i].ID = r.ModelID(l.Models[i].ID)
		if !proto.ValidModelID(l.Models[i].ID) {
			return l, errors.New("invalid routed launcher catalog model")
		}
	}
	l.Args = routeModelArgs(l.Args, &r)
	return l, nil
}

func checkMachineCodexProvider(args []string, codexHome, cwd, home, provider, base string) error {
	// Resolve the same arguments and working directory the child receives, not a synthetic provider flag alone.
	if codexChoosesProvider(args) || codexOnRemote(args) {
		return errors.New("a machine-routed Codex launcher cannot use a different provider or remote host")
	}
	argv := append([]string{"codex"}, routedCodexArgs(args, provider)...)
	cfg, err := codexSourceConfig(argv, []string{"CODEX_HOME=" + codexHome}, cwd, home)
	trusted, trustedErr := codexSourceConfig(append([]string{"codex"}, routedCodexArgs(nil, provider)...), []string{"CODEX_HOME=" + codexHome}, codexHome, home)
	providers, _ := cfg["model_providers"].(map[string]any)
	entry, _ := providers[provider].(map[string]any)
	trustedProviders, _ := trusted["model_providers"].(map[string]any)
	url, _ := entry["base_url"].(string)
	if err != nil || trustedErr != nil || cfg["project_root_markers"] != nil || trusted["project_root_markers"] != nil || !reflect.DeepEqual(entry, trustedProviders[provider]) || cfg["model_provider"] != provider || strings.TrimRight(url, "/") != base || entry["wire_api"] != "responses" {
		return errors.New("the node's configured Codex provider does not match the machine route")
	}
	auth, _ := entry["auth"].(map[string]any)
	if command, _ := auth["command"].(string); command == "" {
		return errors.New("the node's configured Codex provider needs a local auth command")
	}
	return nil
}

func readLauncherCredential(path string) (string, error) {
	// Stat first so a misconfigured FIFO or device cannot block a launch. Bound the actual read as well.
	bad := errors.New("the node launcher credential file must be a readable private regular file with a single token")
	if !filepath.IsAbs(path) {
		return "", bad
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 || st.Size() > 4096 {
		return "", bad
	}
	f, err := os.Open(path)
	if err != nil {
		return "", bad
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || opened.Mode().Perm()&0o077 != 0 {
		return "", bad
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	key := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > 4096 || key == "" {
		return "", bad
	}
	for i := range len(key) {
		if key[i] < 33 || key[i] > 126 {
			return "", bad
		}
	}
	return key, nil
}

func routeModelArgs(args []string, route *proto.LauncherMachineRoute) []string {
	if route == nil {
		return args
	}
	out := slices.Clone(args)
	for i := 0; i < len(out); i++ {
		switch arg := out[i]; {
		case arg == "--":
			return out
		case (arg == "--model" || arg == "-m") && i+1 < len(out):
			i++
			out[i] = route.ModelID(out[i])
		case strings.HasPrefix(arg, "--model="):
			out[i] = "--model=" + route.ModelID(strings.TrimPrefix(arg, "--model="))
		}
	}
	return out
}

func (r *launcherEnvResponse) routeClaudeSettings(args []string, dir string) ([]string, error) {
	path, i := settingsArgIndex(args)
	settings := map[string]any{}
	if i >= 0 {
		var err error
		settings, err = readLauncherSettings(path, "", "")
		if err != nil {
			return nil, errors.New("cannot read Claude settings for the machine route")
		}
		if settings == nil {
			settings = map[string]any{}
		}
	}
	env, _ := settings["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
	}
	// Headers from a current Persona-generated settings file may already have been filtered for this gateway.
	current := env["ANTHROPIC_BASE_URL"] == envValue(r.Env, "ANTHROPIC_BASE_URL") && r.Config != "" && env[managedSettingsConfigEnv] == r.Config
	for _, key := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_CUSTOM_HEADERS"} {
		if key != "ANTHROPIC_CUSTOM_HEADERS" || !current {
			env[key] = envValue(r.Env, key)
		}
	}
	delete(env, "ANTHROPIC_AUTH_TOKEN")
	if r.Route != nil && proto.IsLoopbackLauncherRoute(r.Route.BaseURL) {
		mergeLoopbackSettingsNoProxy(env, r.NoProxyMerge, os.Getenv)
	}
	settings["apiKeyHelper"] = ""
	for _, k := range overrideModelEnvVars {
		if model, ok := env[k].(string); ok {
			env[k] = r.Route.ModelID(model)
		}
	}
	if model, ok := settings["model"].(string); ok {
		settings["model"] = r.Route.ModelID(model)
	}
	settings["env"] = env
	raw, err := json.Marshal(settings)
	if err != nil {
		return nil, errors.New("cannot encode Claude settings for the machine route")
	}
	path, err = writeModelSettings(dir, "machine-route", raw)
	if err != nil {
		return nil, err
	}
	if i < 0 {
		return insertBeforeDashDash(args, []string{"--settings", path}), nil
	}
	args = slices.Clone(args)
	if strings.HasPrefix(args[i], "--settings=") {
		path = "--settings=" + path
	}
	args[i] = path
	return args, nil
}

func routedCodexArgs(args []string, provider string) []string {
	if provider == "" {
		return args
	}
	return append([]string{"-c", "model_provider=" + strconv.Quote(provider)}, args...)
}

func (n *Node) routedModel(launcher, model string) string {
	if l, ok := n.managedLauncher(launcher); ok && l.Route != nil {
		return l.Route.ModelID(model)
	}
	return model
}

// mergeLoopbackSettingsNoProxy idempotently guarantees that loopback addresses stay out of global HTTP(S)/ALL_PROXY
// in Claude Code's highest-precedence --settings env while preserving existing settings, user, and shell entries.
func mergeLoopbackSettingsNoProxy(env map[string]any, userNoProxy map[string]string, lookup func(string) string) {
	get := func(k string) string {
		cur, _ := env[k].(string)
		merged := mergeNoProxy(cur, userNoProxy[k])
		if lookup != nil {
			merged = mergeNoProxy(merged, lookup(k))
		}
		return merged
	}
	upper, lower := addNoProxy(machineRouteLoopbackNoProxy, get)
	env["NO_PROXY"] = upper
	env["no_proxy"] = lower
}

// withLoopbackNoProxy idempotently adds loopback bypass hosts to both NO_PROXY and no_proxy in env without
// dropping inherited entries.
func withLoopbackNoProxy(env []string) []string {
	upper, lower := addNoProxy(machineRouteLoopbackNoProxy, func(k string) string { return netdiag.LastEnvValue(env, k) })
	env = setEnvVar(env, "NO_PROXY", upper)
	return setEnvVar(env, "no_proxy", lower)
}

// appendLoopbackNoProxy appends merged NO_PROXY and no_proxy assignments derived from baseEnv to managed.
func appendLoopbackNoProxy(managed, baseEnv []string) []string {
	upper, lower := addNoProxy(machineRouteLoopbackNoProxy, func(k string) string { return netdiag.LastEnvValue(baseEnv, k) })
	return append(slices.Clone(managed), "NO_PROXY="+upper, "no_proxy="+lower)
}
