package writeboundary

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/writeboundary/ossandbox"
	"golang.org/x/sys/unix"
)

// layerFixture is one computer: a workspace, a credential, agy's own state and the node's directories, all synthetic.
type layerFixture struct {
	root, work, secret, state, node, home, trace string
}

func newLayerFixture(t *testing.T) layerFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := layerFixture{root: root, trace: filepath.Join(root, "agy-state", "trace")}
	for dir, dst := range map[string]*string{"work": &f.work, "secret": &f.secret, "agy-state": &f.state, "node": &f.node, "home": &f.home} {
		*dst = filepath.Join(root, dir)
		if err := os.Mkdir(*dst, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, text := range map[string]string{filepath.Join(f.work, "readme.txt"): "readable", filepath.Join(f.secret, "token"): "synthetic-credential"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f layerFixture) script(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(f.root, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func setAgyWrapper(t *testing.T, argv ...string) {
	t.Helper()
	raw, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PERSONA_AGY_READONLY_WRAPPER", string(raw))
}

// TestMain lets this binary be the personad that a prefix names.
func TestMain(m *testing.M) {
	if len(os.Args) < 2 || os.Args[1] != ossandbox.Command {
		os.Exit(m.Run())
	}
	fmt.Fprintln(os.Stderr, ossandbox.Run(os.Args[2:]))
	os.Exit(1)
}

// personad is a node binary whose write sandbox is a stand-in, for a kernel without Landlock: it runs body, then what
// follows the terminal step and the roots.
func (f layerFixture) personad(t *testing.T, body string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return f.script(t, "personad", `[ "$2" = --outside ] && exec `+self+` "$@"
`+body+`
shift 5
exec "$@"
`)
}

func (f layerFixture) prefix(t *testing.T, bin string, extra ...string) []string {
	t.Helper()
	prefix, err := AgyReadonlySandboxPrefix(bin, f.node, f.home, []string{f.state}, extra)
	if err != nil {
		t.Fatalf("AgyReadonlySandboxPrefix: %v", err)
	}
	return prefix
}

func (f layerFixture) traced(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(f.trace)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Fields(string(raw))
}

func TestAgyReadonlyWrapperRunsOutsideTheWriteSandbox(t *testing.T) {
	f := newLayerFixture(t)
	bin := f.personad(t, "echo write-sandbox >>"+f.trace)
	custom := filepath.Join(f.root, "custom-config")
	plain := f.prefix(t, bin, custom)
	if want := []string{"/usr/bin/env", "TMPDIR=" + filepath.Join(f.node, "agy-readonly-tmp"), bin, ossandbox.Command, "--terminal"}; !slices.Equal(plain[:5], want) || len(plain) != 8 || plain[7] != "--" {
		t.Fatalf("prefix without a wrapper = %q, want %q, the roots and --", plain, want)
	}
	wrapper := f.script(t, "wrapper", `echo "wrapper:$1" >>`+f.trace+`
shift
exec "$@"
`)
	setAgyWrapper(t, wrapper, "limits")
	wrapped := f.prefix(t, bin, custom)
	outside, err := ossandbox.OutsidePrefix(bin, f.home, os.Getenv("PATH"), []string{wrapper, "limits"})
	if err != nil {
		t.Fatal(err)
	}
	// TMPDIR stays where the companion looks for it, and the roots (profile and custom config directories) do not change.
	if want := slices.Concat(plain[:2], outside, plain[2:]); !slices.Equal(wrapped, want) {
		t.Fatalf("prefix with a wrapper = %q, want %q", wrapped, want)
	}
	agy := f.script(t, "agy", `echo "agy:$TMPDIR" >>`+f.trace+"\n")
	if out, err := WrapSandboxCmd(wrapped, exec.Command(agy, "acp")).CombinedOutput(); err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if got, want := f.traced(t), []string{"wrapper:limits", "write-sandbox", "agy:" + filepath.Join(f.node, "agy-readonly-tmp")}; !slices.Equal(got, want) {
		t.Fatalf("layers ran as %q, want %q", got, want)
	}
}

func TestAgyReadonlyWrapperRefusesOneThatCannotRun(t *testing.T) {
	f := newLayerFixture(t)
	plainFile := filepath.Join(f.root, "not-executable")
	if err := os.WriteFile(plainFile, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	quoted := func(argv ...string) string { raw, _ := json.Marshal(argv); return string(raw) }
	for name, tc := range map[string]struct{ value, want string }{
		"missing":           {quoted(filepath.Join(f.root, "missing")), "no such file"},
		"not executable":    {quoted(plainFile), "permission denied"},
		"directory":         {quoted(f.work), "cannot run"},
		"relative":          {quoted("wrapper"), "absolute path"},
		"empty command":     {quoted(""), "absolute path"},
		"no command":        {"[]", "JSON array"},
		"a shell line":      {"/bin/sh -c true", "JSON array"},
		"control character": {quoted("/bin/sh", "a\nb"), "control character"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PERSONA_AGY_READONLY_WRAPPER", tc.value)
			prefix, err := AgyReadonlySandboxPrefix("/node/personad", f.node, f.home, []string{f.state}, nil)
			if err == nil || prefix != nil {
				t.Fatalf("prefix = %q, %v; want a refusal, never the write sandbox alone", prefix, err)
			}
			if layer := AgyReadonlyFailedLayer(err); layer != "wrapper_setting" || !strings.Contains(err.Error(), "PERSONA_AGY_READONLY_WRAPPER") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal %q (%s) must name the setting and say %q", err, layer, tc.want)
			}
		})
	}
}

func TestAgyReadonlyWrapperLeavesOtherSandboxesAlone(t *testing.T) {
	f := newLayerFixture(t)
	before, err := BuildSandboxPrefix("/node/personad", f.home, filepath.Join(f.root, "tmp"), []string{f.state}, nil)
	if err != nil {
		t.Fatal(err)
	}
	setAgyWrapper(t, filepath.Join(f.root, "missing"))
	after, err := BuildSandboxPrefix("/node/personad", f.home, filepath.Join(f.root, "tmp"), []string{f.state}, nil)
	if err != nil || !slices.Equal(before, after) {
		t.Fatalf("main conversation prefix = %q, %v; want %q", after, err, before)
	}
	if argv, err := agyReadonlyWrapper("darwin", os.Getenv(AgyReadonlyWrapperEnv)); argv != nil || err != nil {
		t.Fatalf("macOS wrapper = %q, %v; want none", argv, err)
	}
	for _, unset := range []string{"", "  "} {
		if argv, err := agyReadonlyWrapper("linux", unset); argv != nil || err != nil {
			t.Fatalf("unset wrapper %q = %q, %v; want none", unset, argv, err)
		}
	}
}

func TestCheckAgyReadonlyLayersNamesTheLayerThatDoesNotStart(t *testing.T) {
	f := newLayerFixture(t)
	if err := CheckAgyReadonlyLayers(t.Context(), []string{filepath.Join(f.root, "never-run")}, nil); err != nil {
		t.Fatalf("a computer without a wrapper must not be probed: %v", err)
	}
	if layer := AgyReadonlyFailedLayer(errors.New("any")); layer != "" {
		t.Fatalf("a computer without a wrapper blames %q", layer)
	}
	const passes = "exec \"$@\"\n"
	for name, tc := range map[string]struct{ wrapper, personad, layer, want string }{
		"both start":               {passes, "", "", ""},
		"the channel's HOME":       {`[ "$HOME" = ` + f.home + " ] && " + passes, `[ "$HOME" = /account ] || exit 9`, "", ""},
		"the wrapper fails":        {"echo first >&2; echo 'wrapper: no user namespace' >&2; exit 1\n", "", "wrapper", "wrapper: no user namespace"},
		"the write sandbox fails":  {passes, "echo 'query Landlock: not supported' >&2; exit 1", "write_sandbox", "query Landlock: not supported"},
		"the command is dropped":   {"exit 0\n", "", "wrapper", "did not run cleanly"},
		"a layer writes to stdout": {"echo noise; " + passes, "", "wrapper", "did not run cleanly"},
		"a layer fails silently":   {"exit 7\n", "", "wrapper", "exit status 7"},
		"the wrapper fails later":  {"\"$@\"; exit 3\n", "", "wrapper", "exit status 3"},
	} {
		t.Run(name, func(t *testing.T) {
			setAgyWrapper(t, f.script(t, "wrapper", tc.wrapper))
			err := CheckAgyReadonlyLayers(t.Context(), f.prefix(t, f.personad(t, tc.personad)), map[string]string{"HOME": "/account"})
			if layer := AgyReadonlyFailedLayer(err); layer != tc.layer || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckAgyReadonlyLayers = %v (%s), want %s: %q", err, layer, tc.layer, tc.want)
			}
		})
	}
}

// gone waits for pid to end; a zombie nobody has reaped yet has ended.
func gone(t *testing.T, pid string) bool {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); <-tick.C {
		stat, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
		if err != nil || strings.Contains(string(stat), ") Z ") {
			return true
		}
	}
	return false
}

// A wrapper may start what it wraps instead of becoming it: a check that is given up, or fails, leaves none of it behind.
func TestCheckAgyReadonlyLayersLeavesNothingRunning(t *testing.T) {
	for name, after := range map[string]string{"given up": "wait", "failed": "exit 1"} {
		t.Run(name, func(t *testing.T) {
			f := newLayerFixture(t)
			started := filepath.Join(f.root, "started")
			setAgyWrapper(t, f.script(t, "wrapper", "sleep 300 &\necho $! >"+started+".new && mv "+started+".new "+started+"\n"+after+"\n"))
			prefix := f.prefix(t, f.personad(t, ""))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- CheckAgyReadonlyLayers(ctx, prefix, nil) }()
			var pid []byte
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for deadline := time.Now().Add(10 * time.Second); len(pid) == 0 && time.Now().Before(deadline); <-tick.C {
				pid, _ = os.ReadFile(started)
			}
			if len(pid) == 0 {
				t.Fatal("the wrapper did not start")
			}
			if name == "given up" {
				cancel()
			}
			err := <-done
			if name == "given up" && (!errors.Is(err, context.Canceled) || errors.Is(err, errAgyWrapper)) || name == "failed" && !errors.Is(err, errAgyWrapper) {
				t.Fatalf("CheckAgyReadonlyLayers = %v", err)
			}
			if !gone(t, strings.TrimSpace(string(pid))) {
				t.Fatalf("process %s outlived the check that started it", pid)
			}
		})
	}
}

// realLayers skips where Landlock or bubblewrap cannot start, and returns this binary, which TestMain makes personad, and
// an outer wrapper that hides f's credential and gives what it runs a /dev and process numbers of its own.
func realLayers(t *testing.T, f layerFixture) (bin, wrapper string) {
	t.Helper()
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	bwrap, err := exec.LookPath("bwrap")
	if errno != 0 || abi < 3 || err != nil || exec.Command(bwrap, "--unshare-user", "--bind", "/", "/", "/bin/true").Run() != nil {
		t.Skipf("requires Landlock ABI 3 (ABI %d, %v) and a bubblewrap that can start (%v)", abi, errno, err)
	}
	if bin, err = os.Executable(); err != nil {
		t.Fatal(err)
	}
	return bin, f.script(t, "wrapper", `[ "$LAYER_ACTIVE" = 1 ] && exec "$@"
exec `+bwrap+` --unshare-user --unshare-pid --die-with-parent --cap-drop ALL --setenv LAYER_ACTIVE 1 \
	--bind / / --dev /dev --proc /proc --tmpfs `+f.secret+` --chmod 000 `+f.secret+` -- "$@"
`)
}

// Both layers for real: bubblewrap hides a credential and gives agy a /dev of its own, where a command's terminal opens,
// Landlock refuses workspace writes, and agy's own wrapper, which asks for the outer layer again, finds it in place and
// mounts nothing under Landlock.
func TestAgyReadonlyLayersHoldTogether(t *testing.T) {
	f := newLayerFixture(t)
	bin, wrapper := realLayers(t, f)
	probe := f.script(t, "probe", `cd `+f.work+` || exit 10
[ "$(cat readme.txt)" = readable ] || exit 11
(echo x >new.txt) 2>/dev/null && exit 12
(echo x >readme.txt) 2>/dev/null && exit 13
cat `+f.secret+`/token 2>/dev/null && exit 14
echo ok >`+f.state+`/state.txt || exit 15
echo ok >"$TMPDIR/tmp.txt" || exit 16
(: <>/dev/ptmx) || exit 17
echo reached
`)
	agy := f.script(t, "agy", "exec "+wrapper+" "+probe+"\n")
	setAgyWrapper(t, wrapper)
	prefix := f.prefix(t, bin)
	if err := CheckAgyReadonlyLayers(t.Context(), prefix, nil); err != nil {
		t.Fatal(err)
	}
	if out, err := WrapSandboxCmd(prefix, exec.Command(agy)).CombinedOutput(); err != nil || string(out) != "reached\n" {
		t.Fatalf("both layers: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(f.work, "readme.txt")); err != nil || string(got) != "readable" {
		t.Fatalf("workspace file = %q, %v", got, err)
	}
	// The order before this setting existed: the write sandbox first, then agy's wrapper inside it.
	t.Setenv(AgyReadonlyWrapperEnv, "")
	if out, err := WrapSandboxCmd(f.prefix(t, bin), exec.Command(agy)).CombinedOutput(); err == nil || strings.Contains(string(out), "reached") {
		t.Fatalf("bubblewrap started under Landlock: %v\n%s", err, out)
	}
	// A write sandbox that cannot be set up does not leave agy behind the wrapper alone.
	setAgyWrapper(t, wrapper)
	broken := f.prefix(t, bin, filepath.Join(f.root, "gone"))
	if err := os.Remove(filepath.Join(f.root, "gone")); err != nil {
		t.Fatal(err)
	}
	if err := CheckAgyReadonlyLayers(t.Context(), broken, nil); AgyReadonlyFailedLayer(err) != "write_sandbox" || !strings.Contains(err.Error(), "sandbox path") {
		t.Fatalf("a missing writable root = %v, want the write sandbox's refusal", err)
	}
	if out, err := WrapSandboxCmd(broken, exec.Command(agy)).CombinedOutput(); err == nil || strings.Contains(string(out), "reached") {
		t.Fatalf("agy ran without the write sandbox: %v\n%s", err, out)
	}
}

// Stopping agy is a signal to the process the companion started. What agy ran ends with it, and what it had saved stays.
func TestStoppingReadonlyAgyLeavesNothingRunning(t *testing.T) {
	for name, tc := range map[string]struct {
		wrapped bool
		saved   string
	}{
		"no wrapper": {false, "said\nstopped\n"}, // agy gets the signal itself
		"a wrapper":  {true, "said\n"},           // the wrapper gets it, and its processes end with it
	} {
		t.Run(name, func(t *testing.T) {
			f := newLayerFixture(t)
			bin, wrapper := realLayers(t, f)
			setAgyWrapper(t, wrapper)
			if !tc.wrapped {
				t.Setenv(AgyReadonlyWrapperEnv, "")
			}
			conversation := filepath.Join(f.state, "conversation")
			agy := f.script(t, "agy", `echo said >`+conversation+`
trap 'kill $command; echo stopped >>`+conversation+`; exit' TERM
sleep 300 &
command=$!
echo ready
wait
`)
			cmd := WrapSandboxCmd(f.prefix(t, bin), exec.Command(agy))
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if ready, err := bufio.NewReader(out).ReadString('\n'); err != nil || ready != "ready\n" {
				t.Fatalf("agy said %q, %v", ready, err)
			}
			if err := cmd.Process.Signal(unix.SIGTERM); err != nil {
				t.Fatal(err)
			}
			// Every process agy started holds its stdout, so the end of that is the end of them all.
			ended := make(chan error, 1)
			go func() { _, err := io.Copy(io.Discard, out); ended <- err }()
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("a command outlived agy")
			}
			_ = cmd.Wait() // a wrapper reports the signal, agy's own exit does not
			if got, err := os.ReadFile(conversation); err != nil || string(got) != tc.saved {
				t.Errorf("the saved conversation = %q, %v; want %q", got, err, tc.saved)
			}
		})
	}
}
