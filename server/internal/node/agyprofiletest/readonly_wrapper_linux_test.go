package agyprofiletest_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/runtimepkg"
	"github.com/nwverse/persona/server/internal/writeboundary/ossandbox"
	"golang.org/x/sys/unix"
)

const (
	wrapperEnv     = "PERSONA_AGY_READONLY_WRAPPER"
	connectCommand = "test-connect"
)

// TestMain lets this binary be the personad that a node under test names in its sandbox prefix, and the process its
// companion connects from (dialFromChild).
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == connectCommand {
		c, err := net.Dial("unix", os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		go func() { _, _ = io.Copy(c, os.Stdin); _ = c.Close() }()
		_, _ = io.Copy(os.Stdout, c)
		os.Exit(0)
	}
	if len(os.Args) < 5 || os.Args[1] != ossandbox.Command {
		os.Exit(m.Run())
	}
	err := errors.New(os.Getenv(standInEnv))
	switch own := os.Args[2] != "--outside"; {
	case !own || err.Error() == "":
		err = ossandbox.Run(os.Args[2:])
	case err.Error() == "run":
		argv := os.Args[slices.Index(os.Args, "--")+1:]
		err = syscall.Exec(argv[0], argv, os.Environ())
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func writeWrapper(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
}

// dialFromChild connects to a node's socket from a process of its own: a node does not take its own process for the
// computer's companion, and only that one starts sessions on an account profile.
func dialFromChild(t *testing.T, sock string) io.ReadWriteCloser {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, connectCommand, sock)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	return struct {
		io.Reader
		io.WriteCloser
	}{out, in}
}

// startReadonlyWrapperNode is a node whose own environment configures wrapper, with a companion that is its own package,
// records what it is sent and starts sessions under sid.
func startReadonlyWrapperNode(t *testing.T, wrapper, sid string) (*rpc.Peer, *fakeAgyRuntime, string) {
	t.Helper()
	raw, err := json.Marshal([]string{wrapper, "limits"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(wrapperEnv, string(raw))
	packages := t.TempDir()
	companion := filepath.Join(packages, "persona-antigravity-runtime", "antigravity")
	if err := errors.Join(os.MkdirAll(companion, 0o700), os.WriteFile(filepath.Join(companion, "package.json"), []byte(`{"type":"module"}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(runtimepkg.OverrideEnv, packages)
	hub, sock, cleanup := startResidentAgyPeer(t, nil)
	t.Cleanup(cleanup)
	fr := connectFakeAgy(t, dialFromChild(t, sock), map[string]any{"enforce_readonly": true, "modes": true})
	work := t.TempDir()
	fr.answer = func(method string, _ json.RawMessage) (any, error) {
		if method != "session.start" {
			return map[string]any{"ok": true}, nil
		}
		sess := proto.Session{SessionID: sid, Cwd: work, Status: proto.StatusIdle, Launcher: "agy", AgentLabel: "Antigravity", StartedByPersona: true}
		_ = fr.peer.Notify("runtime.sessions", map[string]any{"sessions": []proto.Session{sess}})
		return map[string]any{"session": sess}, nil
	}
	return hub, fr, work
}

func readonlyStart(work string) map[string]any {
	return map[string]any{
		"cwd": work, "launcher": "agy", "prompt": "inspect", "host": proto.HostAgy, "enforce_readonly": true,
		"readonly_sandbox": []string{"/bin/request-wrapper"}, "env": map[string]string{wrapperEnv: `["/bin/request-wrapper"]`},
	}
}

func sandboxOf(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var p struct {
		Sandbox []string `json:"readonly_sandbox"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p.Sandbox
}

const companionPath = "/companion/bin:/usr/bin:/bin"

// companionRun starts agy as the companion does: behind the sandbox it was sent, in its own environment with the
// channel's over it and a PATH of its own. It returns what agy printed to stdout.
func companionRun(t *testing.T, raw json.RawMessage, agy string) (string, error) {
	t.Helper()
	var p struct {
		Channel struct{ Env map[string]string }
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	argv := append(sandboxOf(t, raw), agy)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "PATH="+companionPath)
	for name, value := range p.Channel.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Stderr = os.Stderr // where the write sandbox says that no terminal opens without a wrapper
	out, err := cmd.Output()
	return string(out), err
}

// startProfileNode is startReadonlyWrapperNode on a computer that also has the account agy@work, whose own home it
// returns after the computer's.
func startProfileNode(t *testing.T, wrapper, sid string) (hub *rpc.Peer, fr *fakeAgyRuntime, start map[string]any, home, profile string) {
	t.Helper()
	hub, fr, work := startReadonlyWrapperNode(t, wrapper, sid)
	home = os.Getenv("HOME")
	if err := node.AddAgyProfile(home, "work", "Work", 10); err != nil {
		t.Fatal(err)
	}
	profile = filepath.Join(home, ".persona", "agy-profiles", "work", "home")
	token := `{"token":{"refresh_token":"synthetic","expiry":"2999-01-01T00:00:00Z"}}`
	if err := os.WriteFile(filepath.Join(profile, ".gemini", "antigravity-cli", "antigravity-oauth-token"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	start = readonlyStart(work)
	start["launcher"] = "agy@work"
	return hub, fr, start, home, profile
}

func TestAgyReadonlyWrapperKeepsTheNodesHomeForAnAccountProfile(t *testing.T) {
	const sid = "agy-33333333-2222-3333-4444-555555555555"
	t.Setenv(standInEnv, "run")
	t.Setenv("SYNTHETIC_KEY", "synthetic-value")
	dir := t.TempDir()
	wrapper, seen, agy := filepath.Join(dir, "wrapper"), filepath.Join(dir, "seen"), filepath.Join(dir, "agy")
	writeWrapper(t, wrapper, `shift
echo "$HOME|$PATH" >>`+seen+`
case "$*" in *synthetic-value*) echo "a value reached the arguments" >>`+seen+`;; esac
exec "$@"
`)
	writeWrapper(t, agy, `echo "$HOME|$PATH|$ANTIGRAVITY_CLI_CONFIG_DIR|$PERSONA_AGY_PROFILE|$SYNTHETIC_KEY"`+"\n")
	hub, fr, start, home, profile := startProfileNode(t, wrapper, sid)
	if _, err := hubCallRaw(t, hub, "session.start", start); err != nil {
		t.Fatalf("read-only start with an account profile: %v", err)
	}
	out, err := companionRun(t, fr.got("session.start")[0], agy)
	want := strings.Join([]string{profile, companionPath, filepath.Join(profile, ".gemini", "antigravity-cli"), "work", "synthetic-value"}, "|") + "\n"
	if err != nil || out != want {
		t.Errorf("agy ran with %q, %v; want its account's environment %q", out, err, want)
	}
	raw, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	// The check before the start and the start itself: the wrapper saw this computer's own HOME and PATH both times.
	got := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(got) != 2 || got[0] != got[1] || !strings.HasPrefix(got[0], home+"|/") || strings.Contains(got[0], companionPath) {
		t.Fatalf("the wrapper ran with HOME|PATH %q, want this computer's (%s) for the check and for the start", got, home)
	}
}

// The same with both layers for real: the wrapper hides what it finds under HOME.
func TestAgyReadonlyLayersHoldForAnAccountProfile(t *testing.T) {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	bwrap, err := exec.LookPath("bwrap")
	if errno != 0 || abi < 3 || err != nil || exec.Command(bwrap, "--unshare-user", "--bind", "/", "/", "/bin/true").Run() != nil {
		t.Skipf("requires Landlock ABI 3 (ABI %d, %v) and a bubblewrap that can start (%v)", abi, errno, err)
	}
	const sid = "agy-44444444-2222-3333-4444-555555555555"
	dir := t.TempDir()
	wrapper, agy := filepath.Join(dir, "wrapper"), filepath.Join(dir, "agy")
	writeWrapper(t, wrapper, `shift
[ -d "$HOME/credentials" ] && set -- --tmpfs "$HOME/credentials" --chmod 000 "$HOME/credentials" -- "$@" || set -- -- "$@"
exec `+bwrap+` --unshare-user --unshare-pid --die-with-parent --cap-drop ALL --bind / / --dev /dev --proc /proc "$@"
`)
	hub, fr, start, home, profile := startProfileNode(t, wrapper, sid)
	work, _ := start["cwd"].(string)
	for path, text := range map[string]string{filepath.Join(home, "credentials", "token"): "host credential", filepath.Join(work, "readme.txt"): "readable"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeWrapper(t, agy, `cat `+home+`/credentials/token 2>/dev/null && echo " was read"
[ "$(cat `+work+`/readme.txt)" = readable ] || echo "the workspace cannot be read"
(echo x >`+work+`/new.txt) 2>/dev/null && echo "the workspace was written"
grep -q synthetic "$HOME/.gemini/antigravity-cli/antigravity-oauth-token" || echo "the account is not signed in"
echo ok >"$ANTIGRAVITY_CLI_CONFIG_DIR/state.txt" || echo "the account's state cannot be written"
`)
	if _, err := hubCallRaw(t, hub, "session.start", start); err != nil {
		t.Fatalf("read-only start with an account profile: %v", err)
	}
	if out, err := companionRun(t, fr.got("session.start")[0], agy); err != nil || out != "" {
		t.Fatalf("both layers around an account profile: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(profile, ".gemini", "antigravity-cli", "state.txt")); err != nil || string(got) != "ok\n" {
		t.Fatalf("the account's state = %q, %v", got, err)
	}
}

// wantLayerRefusal is a refusal in the fixed words for layer, with nothing this computer printed and no path of its.
func wantLayerRefusal(t *testing.T, err error, layer string) {
	t.Helper()
	var ref *rpc.Error
	if !errors.As(err, &ref) || ref.Code != "readonly_unsupported" || ref.Message != i18n.T(i18n.Default, "rpc-errors.readonly_unsupported_"+layer) {
		t.Fatalf("error = %v, want readonly_unsupported in the words for %s", err, layer)
	}
	if want := `{"delivered":"none","reason":"` + layer + `"}`; string(ref.Data) != want {
		t.Fatalf("refusal data = %s, want %s", ref.Data, want)
	}
}

func TestAgyReadonlyWrapperComesOnlyFromTheNode(t *testing.T) {
	const sid = "agy-11111111-2222-3333-4444-555555555555"
	t.Setenv(standInEnv, "run")
	wrapper := filepath.Join(t.TempDir(), "wrapper")
	writeWrapper(t, wrapper, "shift\nexec \"$@\"\n")
	hub, fr, work := startReadonlyWrapperNode(t, wrapper, sid)

	if _, err := hubCallRaw(t, hub, "session.start", readonlyStart(work)); err != nil {
		t.Fatalf("read-only start: %v", err)
	}
	if _, err := hubCallRaw(t, hub, "session.send", map[string]any{"session_id": sid, "text": "next", "readonly_sandbox": []string{"/bin/request-wrapper"}}); err != nil {
		t.Fatalf("read-only send: %v", err)
	}
	hello, err := json.Marshal(fr.helloR)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]json.RawMessage{"runtime.hello": hello, "session.start": fr.got("session.start")[0], "session.send": fr.got("session.send")[0]} {
		sandbox := sandboxOf(t, raw)
		if len(sandbox) != 13 || !strings.HasPrefix(sandbox[1], "TMPDIR=") || !strings.Contains(sandbox[5], `"`+wrapper+`","limits"`) ||
			sandbox[8] != ossandbox.Command || sandbox[9] != "--terminal" || !strings.HasPrefix(sandbox[11], "[") || sandbox[12] != "--" {
			t.Fatalf("%s sandbox = %q, want TMPDIR, this computer's wrapper, then the write sandbox next to agy", name, sandbox)
		}
		if strings.Contains(string(raw), "request-wrapper") {
			t.Fatalf("%s passed on a wrapper the request named: %s", name, raw)
		}
	}
}

func TestAgyReadonlyWrapperFailureRefusesTheSession(t *testing.T) {
	const sid = "agy-22222222-2222-3333-4444-555555555555"
	log, err := os.Create(filepath.Join(t.TempDir(), "node.log"))
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = log // where a node's log goes
	t.Cleanup(func() { os.Stderr = stderr; _ = log.Close() })
	t.Setenv(standInEnv, "run")
	wrapper := filepath.Join(t.TempDir(), "wrapper")
	hub, fr, work := startReadonlyWrapperNode(t, wrapper, sid)
	start := func() error { _, err := hubCallRaw(t, hub, "session.start", readonlyStart(work)); return err }

	wantLayerRefusal(t, start(), "wrapper_setting")
	const works, fails = "shift\nexec \"$@\"\n", "echo \"$0: synthetic wrapper words\" >&2\nexit 1\n"
	writeWrapper(t, wrapper, fails)
	wantLayerRefusal(t, start(), "wrapper")
	writeWrapper(t, wrapper, works)
	t.Setenv(standInEnv, "synthetic write sandbox words")
	wantLayerRefusal(t, start(), "write_sandbox")
	if got := fr.got("session.start"); len(got) != 0 {
		t.Fatalf("the companion was asked to start %d refused sessions", len(got))
	}
	said, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{wrapper + ": no such file", wrapper + ": synthetic wrapper words", "synthetic write sandbox words"} {
		if !strings.Contains(string(said), detail) {
			t.Fatalf("the node's log does not say %q:\n%s", detail, said)
		}
	}

	// A message to a session that did start is refused in the same words when a layer has gone since.
	t.Setenv(standInEnv, "run")
	if err := start(); err != nil {
		t.Fatalf("read-only start: %v", err)
	}
	writeWrapper(t, wrapper, fails)
	_, err = hubCallRaw(t, hub, "session.send", map[string]any{"session_id": sid, "text": "next"})
	wantLayerRefusal(t, err, "wrapper")
	if got := fr.got("session.send"); len(got) != 0 {
		t.Fatalf("the companion was sent %d refused messages", len(got))
	}

	// An ordinary session on the same computer does not go through the wrapper and still starts.
	if _, err := hubCallRaw(t, hub, "session.start", map[string]any{"cwd": work, "launcher": "agy", "prompt": "write", "host": proto.HostAgy}); err != nil {
		t.Fatalf("ordinary start: %v", err)
	}
	got := fr.got("session.start")
	if len(got) != 2 || sandboxOf(t, got[1]) != nil || strings.Contains(string(got[1]), "enforce_readonly") {
		t.Fatalf("ordinary start params = %s, want no sandbox", got)
	}
}

// Without an outer wrapper a write sandbox that cannot be set up is refused in the words this computer always used.
func TestAgyReadonlyRefusalWithoutAWrapper(t *testing.T) {
	t.Setenv(wrapperEnv, "")
	hub, sock, cleanup := startResidentAgyPeer(t, nil)
	t.Cleanup(cleanup)
	fr := dialFakeAgy(t, sock, map[string]any{"enforce_readonly": true, "modes": true})
	if os.Geteuid() == 0 {
		t.Skip("root writes where the node's directory forbids it")
	}
	dir := filepath.Join(os.Getenv("HOME"), ".persona")
	if err := errors.Join(os.RemoveAll(filepath.Join(dir, "agy-readonly-tmp")), os.Chmod(dir, 0o500)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, err := hubCallRaw(t, hub, "session.start", readonlyStart(t.TempDir()))
	var ref *rpc.Error
	if !errors.As(err, &ref) || ref.Code != "readonly_unsupported" || string(ref.Data) != `{"delivered":"none"}` ||
		ref.Message != i18n.T(i18n.Default, "rpc-errors.readonly_unsupported") {
		t.Fatalf("refusal = %+v, want the plain one", ref)
	}
	if got := fr.got("session.start"); len(got) != 0 {
		t.Fatalf("the companion was asked to start %d refused sessions", len(got))
	}
}

// agy cannot run a command without a terminal of its own: the session starts, and its commands are refused in words that
// say so until one can be made.
func TestAgyReadonlyCommandsWaitForATerminalOfTheirOwn(t *testing.T) {
	const sid = "agy-77777777-2222-3333-4444-555555555555"
	t.Setenv(standInEnv, "run")
	wrapper := filepath.Join(t.TempDir(), "wrapper")
	const opens = "shift\nexec \"$@\"\n"
	writeWrapper(t, wrapper, opens)
	hub, fr, work := startReadonlyWrapperNode(t, wrapper, sid)
	if _, err := hubCallRaw(t, hub, "session.start", readonlyStart(work)); err != nil {
		t.Fatalf("read-only start: %v", err)
	}
	ask := func(command string) (allowed bool, message string) {
		t.Helper()
		var res proto.Resolution
		if err := fr.peer.Call(t.Context(), "interaction.create", map[string]any{"interaction": map[string]any{
			"kind": proto.IxPermission, "session_id": sid, "tool_name": "Bash", "tool_input": map[string]string{"command": command}, "enforce_readonly": true,
		}}, &res); err != nil || res.Allow == nil {
			t.Fatalf("permission for %q = %+v, %v", command, res, err)
		}
		return *res.Allow, res.Message
	}
	noTerminal := i18n.T(i18n.Default, "node-dispatch-readonly.deny_no_terminal", i18n.Args{"subject": "Bash"})
	writeWrapper(t, wrapper, "shift\ncase \"$*\" in */dev/ptmx*) echo 'synthetic terminal words' >&2; exit 1;; esac\nexec \"$@\"\n")
	if allowed, message := ask("cat readme.txt"); allowed || message != noTerminal || strings.Contains(message, "synthetic") {
		t.Errorf("a read without a terminal: allowed %v, %q; want %q", allowed, message, noTerminal)
	}
	if allowed, message := ask("rm readme.txt"); allowed || message == noTerminal {
		t.Errorf("a write without a terminal: allowed %v, %q; want the refusal of a write", allowed, message)
	}
	writeWrapper(t, wrapper, opens)
	if allowed, message := ask("cat readme.txt"); !allowed {
		t.Errorf("a read once a terminal opens is refused: %q", message)
	}
}
