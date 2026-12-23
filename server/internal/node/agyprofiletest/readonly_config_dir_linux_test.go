package agyprofiletest_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"golang.org/x/sys/unix"
)

// startConfigDirNode is startProfileNode on a computer that also has these launchers, each named after its environment.
func startConfigDirNode(t *testing.T, sid string, launchers map[string]string) (hub *rpc.Peer, fr *fakeAgyRuntime, start map[string]any, home, profile string) {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "wrapper")
	writeWrapper(t, wrapper, "shift\nexec \"$@\"\n")
	hub, fr, start, home, profile = startProfileNode(t, wrapper, sid)
	var managed []proto.ManagedLauncher
	for name, env := range launchers {
		managed = append(managed, proto.ManagedLauncher{Name: name, Agent: "agy", Env: env, Rev: "r1"})
	}
	if _, err := hubCallRaw(t, hub, "launchers.managed", map[string]any{"launchers": managed}); err != nil {
		t.Fatal(err)
	}
	return hub, fr, start, home, profile
}

// startedWith starts an enforced read-only session through launcher and returns what the companion was sent.
func startedWith(t *testing.T, hub *rpc.Peer, fr *fakeAgyRuntime, start map[string]any, launcher string) json.RawMessage {
	t.Helper()
	start["launcher"] = launcher
	if _, err := hubCallRaw(t, hub, "session.start", start); err != nil {
		t.Fatalf("read-only start through %s: %v", launcher, err)
	}
	got := fr.got("session.start")
	return got[len(got)-1]
}

// Which directories a read-only agy may write, whole and in order: a launcher's own ANTIGRAVITY_CLI_CONFIG_DIR adds that
// directory and nothing above it, and nobody else's list depends on that.
func TestAgyReadonlyWritableDirectoriesOfEachLauncher(t *testing.T) {
	const sid = "agy-55555555-2222-3333-4444-555555555555"
	t.Setenv(standInEnv, "run")
	moved := filepath.Join(t.TempDir(), "moved")
	movedData := filepath.Join(moved, ".gemini", "antigravity-cli")
	hub, fr, start, home, profile := startConfigDirNode(t, sid, map[string]string{
		"gw-plain":     "SYNTHETIC_SETTING=1",
		"gw-home-only": "HOME=" + moved,
		"gw-blank":     "ANTIGRAVITY_CLI_CONFIG_DIR=\nSYNTHETIC_SETTING=1",
		"gw-in-home":   "ANTIGRAVITY_CLI_CONFIG_DIR=~/.agy-b",
		"gw-moved":     "HOME=" + moved + "\nANTIGRAVITY_CLI_CONFIG_DIR=" + movedData,
		"gw-posing":    "HOME=" + moved + "\nPERSONA_AGY_PROFILE=work\nANTIGRAVITY_CLI_CONFIG_DIR=" + movedData,
	})
	common := []string{filepath.Join(home, ".gemini", "antigravity-cli"), filepath.Join(home, ".persona", "agy-readonly-tmp")}
	for _, tc := range []struct {
		launcher string
		extra    []string
	}{
		{"agy", nil},
		{"agy@work", []string{filepath.Join(profile, ".gemini", "antigravity-cli"), filepath.Join(profile, ".gemini")}},
		{"gw-plain", nil},
		{"gw-home-only", nil},
		{"gw-blank", nil},
		{"gw-in-home", []string{filepath.Join(home, ".agy-b")}},
		{"gw-moved", []string{movedData}},
		{"gw-posing", []string{movedData}},
	} {
		t.Run(tc.launcher, func(t *testing.T) {
			sandbox := sandboxOf(t, startedWith(t, hub, fr, start, tc.launcher))
			var roots []string
			if len(sandbox) < 3 || json.Unmarshal([]byte(sandbox[len(sandbox)-2]), &roots) != nil {
				t.Fatalf("sandbox = %q, want one that names its writable directories", sandbox)
			}
			if want := slices.Concat(common, tc.extra); !slices.Equal(roots, want) {
				t.Fatalf("writable directories = %q\nwant %q", roots, want)
			}
		})
	}
}

// The same with the write sandbox for real: what agy itself can and cannot write behind it.
func TestAgyReadonlyConfigDirectoryHolds(t *testing.T) {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 || abi < 3 {
		t.Skipf("requires Landlock ABI 3 (ABI %d, %v)", abi, errno)
	}
	const sid = "agy-66666666-2222-3333-4444-555555555555"
	hub, fr, start, home, profile := startConfigDirNode(t, sid, map[string]string{"gw-in-home": "ANTIGRAVITY_CLI_CONFIG_DIR=" + filepath.Join("~", ".agy-b")})
	config := filepath.Join(home, ".agy-b")
	if err := errors.Join(os.Mkdir(filepath.Join(home, ".agy-bak"), 0o700), os.WriteFile(filepath.Join(home, ".profile"), []byte("mine\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	agy := filepath.Join(t.TempDir(), "agy")
	// agy saves the way sqlite and its settings do: folders of its own, a journal beside the file, a rename over it.
	writeWrapper(t, agy, `save() {
	mkdir -p "$1/conversations" && echo one >"$1/conversations/c.db-journal" && echo two >"$1/conversations/c.db" &&
		rm "$1/conversations/c.db-journal" && echo new >"$1/settings.json.tmp" && mv "$1/settings.json.tmp" "$1/settings.json"
}
denied() { ( eval "$1" ) 2>/dev/null && echo "allowed: $1"; }
if [ -n "$PERSONA_AGY_PROFILE" ]; then
	save "$HOME/.gemini/antigravity-cli" && mkdir -p "$HOME/.gemini/config/projects" && echo ok >"$HOME/.gemini/config/config.json" || echo "the account cannot save"
	denied 'echo x >"$HOME/escaped"'
else
	save "`+config+`" || echo "the config directory cannot be written"
	save "`+home+`/.gemini/antigravity-cli" || echo "the default directory cannot be written"
	[ "$(cat "`+home+`/.profile")" = mine ] || echo "the home directory cannot be read"
	denied 'echo x >"`+home+`/escaped"'
	denied 'mkdir "`+home+`/escaped-dir"'
	denied 'echo x >>"`+home+`/.profile"'
	denied 'rm "`+home+`/.profile"'
	denied 'mv "`+config+`/settings.json" "`+home+`/escaped"'
	denied 'echo x >"`+home+`/.agy-bak/escaped"'
	denied 'echo x >"`+home+`/.gemini/escaped"'
fi
true
`)
	for _, launcher := range []string{"gw-in-home", "agy@work"} {
		if out, err := companionRun(t, startedWith(t, hub, fr, start, launcher), agy); err != nil || out != "" {
			t.Errorf("agy through %s: %v\n%s", launcher, err, out)
		}
	}
	for path, want := range map[string]string{
		filepath.Join(home, ".profile"):                                         "mine\n",
		filepath.Join(config, "settings.json"):                                  "new\n",
		filepath.Join(config, "conversations", "c.db"):                          "two\n",
		filepath.Join(profile, ".gemini", "antigravity-cli", "settings.json"):   "new\n",
		filepath.Join(profile, ".gemini", "config", "config.json"):              "ok\n",
		filepath.Join(home, ".gemini", "antigravity-cli", "conversations/c.db"): "two\n",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", path, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "escaped")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file was left in the home directory: %v", err)
	}
}
