package writeboundary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/osproc"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/writeboundary/ossandbox"
)

// AgyReadonlySandboxSupported reports whether the host OS can enforce an Antigravity write sandbox.
func AgyReadonlySandboxSupported() bool {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return false
	}
	probeDir, err := os.MkdirTemp("", "persona-agy-ro-probe-*")
	if err != nil {
		return false
	}
	defer func() { _ = os.RemoveAll(probeDir) }()
	cmd, err := ossandbox.Prefix("/bin/true", []string{probeDir})
	return err == nil && len(cmd) > 0
}

// AgyChannelExtraDirs extracts the writable Antigravity config directory from a channel env map, and nothing above it:
// a launcher may put it anywhere, and the parent of ~/.agy-b is the whole home directory. Next to its data directory agy
// 1.6.0 writes only .gemini/config (config.json, mcp_config.json, .migrated, projects), on its first start under a HOME,
// and it starts and saves its conversations without them.
func AgyChannelExtraDirs(env map[string]string) []string {
	if cfgDir := strings.TrimSpace(env["ANTIGRAVITY_CLI_CONFIG_DIR"]); cfgDir != "" {
		return []string{cfgDir}
	}
	return nil
}

// AgyReadonlyWrapperEnv names this computer's own outer wrapper for enforced read-only Antigravity: the command that
// adds its resource limits or its credential isolation, as a JSON array of arguments. It is read only from the node's
// startup environment, so no session, model, launcher or hub request can choose it. Linux only.
const AgyReadonlyWrapperEnv = "PERSONA_AGY_READONLY_WRAPPER"

var (
	errAgyWrapperSetting = errors.New("the outer wrapper's setting is not usable")
	errAgyWrapper        = errors.New("the outer wrapper cannot start")
)

func agyReadonlyWrapperSet() bool {
	return runtime.GOOS == "linux" && strings.TrimSpace(os.Getenv(AgyReadonlyWrapperEnv)) != ""
}

// AgyReadonlyFailedLayer names what err says is not ready for an enforced read-only agy: "wrapper_setting", "wrapper"
// or "write_sandbox". It is "" on a computer without an outer wrapper, where a refusal has no layer to tell apart.
func AgyReadonlyFailedLayer(err error) string {
	switch {
	case err == nil || !agyReadonlyWrapperSet():
		return ""
	case errors.Is(err, errAgyWrapperSetting):
		return "wrapper_setting"
	case errors.Is(err, errAgyWrapper):
		return "wrapper"
	default:
		return "write_sandbox"
	}
}

// agyReadonlyWrapper parses AgyReadonlyWrapperEnv's value. None configured is none; one that cannot run is an error,
// never a start with one layer less.
func agyReadonlyWrapper(goos, value string) ([]string, error) {
	if goos != "linux" || strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var argv []string
	if err := json.Unmarshal([]byte(value), &argv); err != nil || len(argv) == 0 {
		return nil, fmt.Errorf("%w: %s must be a JSON array of command arguments", errAgyWrapperSetting, AgyReadonlyWrapperEnv)
	}
	for _, arg := range argv {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return nil, fmt.Errorf("%w: %s has an argument with a control character", errAgyWrapperSetting, AgyReadonlyWrapperEnv)
		}
	}
	if !filepath.IsAbs(argv[0]) {
		return nil, fmt.Errorf("%w: %s must start with an absolute path, not %q", errAgyWrapperSetting, AgyReadonlyWrapperEnv, argv[0])
	}
	if _, err := exec.LookPath(argv[0]); err != nil {
		return nil, fmt.Errorf("%w: the command in %s cannot run: %w", errAgyWrapperSetting, AgyReadonlyWrapperEnv, err)
	}
	return argv, nil
}

const agyReadonlyProbe = "persona-readonly-ready"

// CheckAgyReadonlyLayers runs prefix once around a harmless command when this computer has an outer wrapper, in the
// environment agy itself would get (this process's, with the channel's env over it), so a layer that cannot start here
// refuses the session before anything reaches agy. A failure is then narrowed down to the layer that is not ready.
func CheckAgyReadonlyLayers(ctx context.Context, prefix []string, env map[string]string) error {
	if len(prefix) == 0 || !agyReadonlyWrapperSet() {
		return nil
	}
	err := probeAgyLayers(ctx, 15*time.Second, prefix, env, "/bin/echo", agyReadonlyProbe)
	if err == nil {
		return nil
	}
	// OutsidePrefix ends at the first "--"; what follows is the write sandbox.
	outside := probeAgyLayers(ctx, 5*time.Second, prefix[:slices.Index(prefix, "--")+1], env, "/bin/echo", agyReadonlyProbe)
	switch {
	case ctx.Err() != nil:
		return ctx.Err() // a request that was given up says nothing about the layers
	case outside != nil:
		return fmt.Errorf("%w: %w", errAgyWrapper, err)
	default:
		return fmt.Errorf("the write sandbox cannot start behind the outer wrapper: %w", err)
	}
}

// agyTerminals remembers the prefixes behind which a terminal opened. One that did not is tried again.
var agyTerminals sync.Map

// AgyReadonlyTerminalError says why agy cannot run commands behind prefix, nil when it can: it opens a terminal for
// each, and may only in a /dev/pts of its own, which this computer's outer wrapper gives it (ossandbox.TerminalPrefix).
// It is always nil on macOS, whose write sandbox has no such step.
func AgyReadonlyTerminalError(ctx context.Context, prefix []string) error {
	key := strings.Join(prefix, "\x00")
	if _, opened := agyTerminals.Load(key); opened || runtime.GOOS != "linux" {
		return nil
	}
	err := probeAgyLayers(ctx, 15*time.Second, prefix, nil, "/bin/sh", "-c", ": <>/dev/ptmx && echo "+agyReadonlyProbe)
	if err == nil {
		agyTerminals.Store(key, true)
	}
	return err
}

// probeAgyLayers runs command, which prints agyReadonlyProbe and changes nothing, behind prefix. The answer must be the
// command's alone: whatever a layer prints to stdout would corrupt agy's protocol stream. A layer may leave its own
// children behind (a wrapper that starts what it wraps instead of becoming it), so the whole group ends with a probe
// that did not succeed.
func probeAgyLayers(ctx context.Context, within time.Duration, prefix []string, env map[string]string, command ...string) error {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, prefix[0], append(slices.Clone(prefix[1:]), command...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = "/", os.Environ(), &stdout, &stderr, time.Second
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.SysProcAttr = osproc.GroupAttr()
	cmd.Cancel = func() error { return osproc.StopGroup(cmd.Process.Pid, true) }
	err := cmd.Run()
	if err == nil && strings.TrimSpace(stdout.String()) == agyReadonlyProbe {
		return nil
	}
	if cmd.Process != nil {
		_ = osproc.StopGroup(cmd.Process.Pid, true)
	}
	if err == nil {
		err = errors.New("the command behind it did not run cleanly")
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("%w (%w)", ctx.Err(), err)
	}
	said := bytes.TrimSpace(stderr.Bytes())
	return fmt.Errorf("%w; stderr: %q", err, said[max(0, len(said)-2000):]) // the layer that gave up speaks last
}

// AgyReadonlySandboxPrefix builds an OS write-denial sandbox prefix for an Antigravity companion
// running an enforced read-only dispatch: only Persona's private agy state dirs and an out-of-workspace
// temp dir are writable. This computer's outer wrapper goes in front of the write sandbox, which stays next to agy:
// a process under Landlock can no longer mount, so a wrapper that isolates by mounting (bubblewrap) cannot start
// inside it. The wrapper runs under this node's HOME and PATH, not an account profile's (ossandbox.OutsidePrefix).
// TMPDIR keeps its place in front of both, where the companion reads it (acp.js).
func AgyReadonlySandboxPrefix(bin, dir, home string, agyDirs, extra []string) ([]string, error) {
	wrapper, err := agyReadonlyWrapper(runtime.GOOS, os.Getenv(AgyReadonlyWrapperEnv))
	if err != nil {
		return nil, err
	}
	tmp := ""
	switch {
	case dir != "":
		tmp = filepath.Join(dir, "agy-readonly-tmp")
	case home != "":
		tmp = filepath.Join(home, ".persona", "agy-readonly-tmp")
	default:
		tmp, err = os.MkdirTemp("", "persona-agy-readonly-tmp-*")
		if err != nil {
			return nil, fmt.Errorf("prepare Antigravity read-only temp dir: %w", err)
		}
	}
	roots := append(append([]string{}, agyDirs...), tmp)
	for _, extraDir := range extra {
		if expanded := proto.ExpandHome(strings.TrimSpace(extraDir), home); expanded != "" && filepath.IsAbs(expanded) {
			roots = append(roots, filepath.Clean(expanded))
		}
	}
	canonical := CanonicalRoots(home, roots)
	if len(canonical) == 0 {
		return nil, errors.New("Antigravity read-only sandbox has no state directories")
	}
	for _, root := range canonical {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, fmt.Errorf("prepare Antigravity read-only sandbox: %w", err)
		}
	}
	canonicalTmp := tmp
	if realTmp, err := filepath.EvalSymlinks(tmp); err == nil && filepath.IsAbs(realTmp) {
		canonicalTmp = realTmp
	}
	prefix, err := ossandbox.TerminalPrefix(bin, canonical)
	if err != nil {
		return nil, err
	}
	var outside []string
	if len(wrapper) > 0 {
		if outside, err = ossandbox.OutsidePrefix(bin, home, os.Getenv("PATH"), wrapper); err != nil {
			return nil, fmt.Errorf("%w: %w", errAgyWrapper, err)
		}
	}
	return slices.Concat([]string{"/usr/bin/env", "TMPDIR=" + canonicalTmp}, outside, prefix), nil
}
