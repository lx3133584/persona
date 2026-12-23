package ossandbox

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// terminalCommandEnv makes this binary run the script it holds in a terminal it opens, as agy runs every command.
const terminalCommandEnv = "TEST_TERMINAL_COMMAND"

// sandboxedTest is this binary running the calling test alone, which is what a sandbox prefix (its own first word left
// out) goes behind. A process that was started this way does its part here and does not return.
func sandboxedTest(t *testing.T) []string {
	t.Helper()
	if entry := slices.Index(os.Args, Command); entry >= 0 {
		t.Fatal(Run(os.Args[entry+1:]))
	}
	if script := os.Getenv(terminalCommandEnv); script != "" {
		terminal, err := pty.Start(exec.Command("/bin/sh", "-c", script))
		if err != nil {
			t.Fatalf("failed to create PTY: %v", err)
		}
		_, _ = io.Copy(os.Stdout, terminal) // the read fails once the command has ended
		os.Exit(0)                          // with the command's output alone
	}
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 || abi < 3 {
		t.Skipf("requires Landlock ABI 3 or newer (ABI %d, %v)", abi, errno)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{self, "-test.run=^" + t.Name() + "$", "--"}
}

// outerWrapper is bubblewrap with what args make of /dev, and what start (a shell script, or none) does before the rest.
func outerWrapper(t *testing.T, start string, args ...string) []string {
	t.Helper()
	argv := slices.Concat([]string{"bwrap", "--die-with-parent", "--unshare-user", "--bind", "/", "/"}, args, []string{"--", "/bin/sh", "-c", start + "\nexec \"$@\"", "sh"})
	if out, err := exec.Command(argv[0], append(argv[1:], "/bin/true")...).CombinedOutput(); err != nil {
		t.Skipf("requires a bubblewrap that can start: %v\n%s", err, out)
	}
	return argv
}

// workspace is a directory a sandbox must keep as it is, the writes to try there and to another terminal of this user,
// and the check that none of them arrived.
func workspace(t *testing.T) (dir string, writes []string, unchanged func()) {
	t.Helper()
	dir = t.TempDir()
	files := map[string]string{"readme.txt": "readable\n", "second.txt": "second\n"}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The second of the two has a number that the first terminal of a new /dev/pts does not get.
	var master, tty *os.File
	for range 2 {
		var err error
		if master, tty, err = pty.Open(); err != nil {
			t.Fatal(err)
		}
		m, s := master, tty
		t.Cleanup(func() { _ = s.Close(); _ = m.Close() })
	}
	writes = []string{
		"echo x >new.txt", "echo x >>readme.txt", ": >readme.txt", "/bin/sh -c 'echo x >child.txt'", "mkdir made",
		"ln -s readme.txt link", "ln readme.txt hard", "mv readme.txt moved.txt", "rm -f second.txt",
		"echo x >" + tty.Name(), fmt.Sprintf("echo x >/proc/%d/root%s", os.Getpid(), tty.Name()),
		fmt.Sprintf("echo x >/proc/%d/fd/%d", os.Getpid(), tty.Fd()),
	}
	return dir, writes, func() {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != len(files) {
			t.Errorf("workspace = %v, %v; want it unchanged", entries, err)
		}
		for name, text := range files {
			if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != text {
				t.Errorf("%s = %q, %v; want %q", name, got, err, text)
			}
		}
		_, _ = fmt.Fprintln(tty, "end")
		if line, err := bufio.NewReader(master).ReadString('\n'); err != nil || line != "end\r\n" {
			t.Errorf("the other terminal shows %q, %v; want nothing from the sandbox", line, err)
		}
	}
}

func tryAll(writes []string) string {
	var script strings.Builder
	for _, write := range writes {
		script.WriteString("( " + write + " ) 2>/dev/null && echo \"wrote: " + write + "\"\n")
	}
	return script.String()
}

// A command gets terminals when the wrapper in front of the sandbox made a /dev/pts for it, and sees no other there.
func TestTerminalSandboxShowsACommandOnlyItsOwnTerminal(t *testing.T) {
	test := sandboxedTest(t)
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := TerminalPrefix(test[0], []string{state})
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, dir string, writes, argv []string) string {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), terminalCommandEnv+"="+`test -t 0 && test -t 1 && cat readme.txt && echo saved >"`+state+`/saved.txt" && echo x >/dev/null || echo "cannot run"
echo "sees:" /dev/pts/*
`+tryAll(writes))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("a command in a terminal: %v\n%s", err, out)
		}
		return strings.ReplaceAll(string(out), "\r\n", "\n")
	}
	t.Run("control", func(t *testing.T) {
		// Without the sandbox every one of these writes works, so a refusal below is the sandbox's.
		dir, writes, _ := workspace(t)
		read, wrote, _ := strings.Cut(run(t, dir, writes, test[:2]), "sees:")
		_, wrote, _ = strings.Cut(wrote, "\n")
		if read != "readable\n" || wrote != "wrote: "+strings.Join(writes, "\nwrote: ")+"\n" {
			t.Fatalf("without the sandbox: %q\n%s", read, wrote)
		}
	})
	t.Run("sandbox", func(t *testing.T) {
		dir, writes, unchanged := workspace(t)
		argv := slices.Concat(outerWrapper(t, "", "--dev", "/dev"), test, prefix[1:], test[:2])
		if got, want := run(t, dir, writes, argv), "readable\nsees: /dev/pts/0 /dev/pts/ptmx\n"; got != want {
			t.Errorf("behind the sandbox:\n%s\nwant:\n%s", got, want)
		}
		unchanged()
		if got, err := os.ReadFile(filepath.Join(state, "saved.txt")); err != nil || string(got) != "saved\n" {
			t.Errorf("the sandbox's own directory: %q, %v", got, err)
		}
	})
}

// Whatever is at /dev/pts stays closed unless it is a devpts of the process's own; the process starts all the same.
func TestSandboxOpensNoOtherDirectoryAsTerminals(t *testing.T) {
	test := sandboxedTest(t)
	state := t.TempDir()
	plain, err := Prefix(test[0], []string{state})
	if err != nil {
		t.Fatal(err)
	}
	asked, err := TerminalPrefix(test[0], []string{state})
	if err != nil {
		t.Fatal(err)
	}
	unknown := slices.Clone(asked)
	unknown[slices.Index(unknown, terminalFlag)+1] = "0"
	const shares = "is the one this computer shares"
	for name, tc := range map[string]struct {
		dev    []string // nil: no wrapper
		start  string
		prefix []string
		want   string
	}{
		"no terminals asked for":        {nil, "", plain, ""},
		"no wrapper":                    {nil, "", asked, shares},
		"the computer's /dev":           {[]string{"--dev-bind", "/dev", "/dev"}, "", asked, shares},
		"an ordinary directory":         {[]string{"--dev", "/dev", "--tmpfs", "/dev/pts", "--dir", "/dev/pts/old"}, "echo x >/dev/pts/file", asked, "is not a devpts"},
		"a link":                        {[]string{"--tmpfs", "/dev", "--dev-bind", "/dev/null", "/dev/null", "--dev-bind", "/dev/tty", "/dev/tty", "--symlink", t.TempDir(), "/dev/pts"}, "", asked, "open /dev/pts"},
		"another process's terminals":   {[]string{"--dev", "/dev"}, "exec 9<>/dev/ptmx", asked, "already holds a terminal"},
		"a node without any to compare": {[]string{"--dev", "/dev"}, "", unknown, "could not identify"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, writes, unchanged := workspace(t)
			var wrapper []string
			if tc.dev != nil {
				wrapper = outerWrapper(t, tc.start, tc.dev...)
			}
			writes = append(writes, ": <>/dev/ptmx", "echo x >/dev/pts/new", ": >/dev/pts/file", "rm /dev/pts/file", "rmdir /dev/pts/old", "mkdir /dev/pts/made")
			argv := slices.Concat(wrapper, test, tc.prefix[1:], []string{"/bin/sh", "-c", "cat readme.txt\n" + tryAll(writes) + "true"})
			var stderr strings.Builder
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Dir, cmd.Stderr = dir, &stderr
			if out, err := cmd.Output(); err != nil || string(out) != "readable\n" {
				t.Errorf("behind the sandbox: %v\n%s\n%s", err, out, &stderr)
			}
			if said := stderr.String(); !strings.Contains(said, tc.want) || (tc.want == "") != (said == "") {
				t.Errorf("stderr = %q, want %q", said, tc.want)
			}
			unchanged()
		})
	}
}

// The directory a command gets is the one that was checked, not what is mounted at its path by then.
func TestSandboxOpensTheTerminalsItChecked(t *testing.T) {
	const sharedEnv = "TEST_SHARED_TERMINALS"
	if raw := os.Getenv(sharedEnv); raw != "" {
		shared, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		checked, err := ownTerminals(shared)
		if err != nil {
			t.Fatal(err)
		}
		inherited, err := unix.Dup(int(checked.Fd())) // how the command reaches it once something else is at its path
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(unix.Mount("tmpfs", terminalsDir, "tmpfs", 0, ""), os.WriteFile(terminalsDir+"/file", nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		t.Fatal(replaceWithRestrictedProcess([]string{t.TempDir()}, checked, []string{"/bin/sh", "-c", fmt.Sprintf(`
(: <>/proc/self/fd/%d/ptmx) && echo "the checked directory is open"
(echo x >>/dev/pts/file) 2>/dev/null || echo "the other one is closed"`, inherited)}))
	}
	test := sandboxedTest(t)
	argv := append(outerWrapper(t, "mount -t tmpfs tmpfs /dev/shm || exit", "--dev", "/dev", "--uid", "0", "--gid", "0", "--cap-add", "CAP_SYS_ADMIN"), test[:2]...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), sharedEnv+"="+strconv.FormatUint(sharedTerminals(), 10))
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "the checked directory is open\nthe other one is closed\n" {
		t.Fatalf("after another mount at %s: %v\n%s", terminalsDir, err, out)
	}
}

// A sandbox that asked for no terminals starts where there are none.
func TestSandboxStartsWithoutTerminalDevices(t *testing.T) {
	test := sandboxedTest(t)
	argv := append(outerWrapper(t, "", "--tmpfs", "/dev", "--dev-bind", "/dev/null", "/dev/null", "--dev-bind", "/dev/tty", "/dev/tty"),
		test[0], "-test.v", "-test.run=^TestLandlockAppliesToProcessAndChild$")
	if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
		t.Fatalf("with /dev/null and /dev/tty alone: %v\n%s", err, out)
	}
}
