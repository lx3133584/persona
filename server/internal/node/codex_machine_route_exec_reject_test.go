package node

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// checkRejection: err names file, the script being checked, line, and a part of the rule.
func checkRejection(t *testing.T, err error, file string, line int, rule string) {
	t.Helper()
	if err == nil {
		t.Fatal("accepted, want a refusal")
	}
	var got *routeRejection
	if !errors.As(err, &got) {
		t.Fatalf("no place in %v", err)
	}
	real, evalErr := filepath.EvalSymlinks(file)
	if evalErr != nil {
		t.Fatal(evalErr)
	}
	if got.file != file && got.file != real || got.line != line || !strings.Contains(string(got.rule), rule) {
		t.Fatalf("refused with %v, want %s line %d: …%s…", err, file, line, rule)
	}
}

func routeFixtureCodex(home string) string {
	return filepath.Join(home, ".local/share/fnm/aliases/default/bin/codex")
}

// precheckEntry is an entry script with the one accepted check before exec.
const precheckEntry = `#!/bin/sh
# Ask first, then start.
check="$HOME/.local/bin/example-check"
if [ -x "$check" ]; then
  "$check" ask codex </dev/null >&2 || [ "$?" != 77 ] || exit 77
fi
exec "$HOME/.local/share/fnm/aliases/default/bin/codex" "$@"
`

func TestCodexMachineRoutePrecheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX launcher scripts are not used on Windows")
	}
	home, real, _, sandboxed, _, cwd := setupSymlinkHomeCodexSandboxFixture(t)
	entry := filepath.Join(real, ".local", "entry", "codex")
	program := writePrivateExec(t, filepath.Join(real, ".local", "bin", "example-check"), "#!/bin/sh\nexit 0\n", 0o755)
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	check := func(t *testing.T, src string) error {
		t.Helper()
		writePrivateExec(t, entry, src, 0o755)
		return checkCodexMachineRoute(entry, home, cwd, env)
	}
	const run = `  "$check" ask codex </dev/null >&2 || [ "$?" != 77 ] || exit 77`
	const runLine = 5
	for name, edit := range map[string][2]string{
		"named program":       {"", ""},
		"output thrown away":  {">&2", ">/dev/null"},
		"explicit numbers":    {"</dev/null >&2", "0</dev/null 1>&2"},
		"braced home":         {`"$HOME/.local/bin/example-check"`, `"${HOME}/.local/bin/example-check"`},
		"written out path":    {`"$HOME/.local/bin/example-check"`, `"` + program + `"`},
		"another exit code":   {`!= 77 ] || exit 77`, `!= 3 ] || exit 3`},
		"no words":            {" ask codex", ""},
		"in front of sandbox": {`exec "$HOME/.local/share/fnm/aliases/default/bin/codex"`, `exec "$HOME/.local/bin/sandbox-runner" codex "$HOME/.local/share/fnm/aliases/default/bin/codex"`},
	} {
		t.Run(name, func(t *testing.T) {
			if err := check(t, strings.Replace(precheckEntry, edit[0], edit[1], 1)); err != nil {
				t.Fatal(err)
			}
			if codexCLIExecutable(entry) {
				t.Fatal("an entry script must not join a shared daemon")
			}
		})
	}
	t.Run("without a name", func(t *testing.T) {
		src := strings.Replace(precheckEntry, "check=\"$HOME/.local/bin/example-check\"\n", "", 1)
		if err := check(t, strings.ReplaceAll(src, `"$check"`, `"$HOME/.local/bin/example-check"`)); err != nil {
			t.Fatal(err)
		}
	})

	for _, function := range []string{"BASH_FUNC_[%%=() { CODEX_HOME=/other; }", "BASH_FUNC_exit%%=() { :; }", "BASH_FUNC_[()=() { :; }"} {
		t.Run("function in the environment "+function[:12], func(t *testing.T) {
			writePrivateExec(t, entry, precheckEntry, 0o755)
			checkRejection(t, checkCodexMachineRoute(entry, home, cwd, append(slices.Clone(env), function)), entry, 4, "shell function")
		})
	}
	t.Run("name bash rewrites", func(t *testing.T) {
		src := strings.ReplaceAll(strings.Replace(precheckEntry, "check=", "_=", 1), "$check", "$_")
		checkRejection(t, check(t, src), entry, 3, "new lower-case name")
	})
	t.Run("other function in the environment", func(t *testing.T) {
		writePrivateExec(t, entry, precheckEntry, 0o755)
		if err := checkCodexMachineRoute(entry, home, cwd, append(slices.Clone(env), "BASH_FUNC_which%%=() { :; }")); err != nil {
			t.Fatal(err)
		}
	})

	const form = "before exec only one check is allowed"
	// A file exec itself would not name.
	writePrivateExec(t, filepath.Join(real, ".local", "bin", "example\ncheck"), "#!/bin/sh\n", 0o755)
	for name, tc := range map[string]struct {
		old, new string
		line     int
		rule     string
	}{
		"caller's arguments":        {"ask codex", `ask "$@"`, runLine, "never the caller's arguments"},
		"one caller's argument":     {"ask codex", `ask "$1"`, runLine, "never the caller's arguments"},
		"variable argument":         {"ask codex", `ask "$HOME"`, runLine, "never the caller's arguments or a variable"},
		"command in an argument":    {"ask codex", `ask "$(id)"`, runLine, "never the caller's arguments"},
		"input left open":           {" </dev/null", "", runLine, "must read from /dev/null"},
		"input from elsewhere":      {"</dev/null", "</etc/hosts", runLine, "only be redirected"},
		"output left open":          {" >&2", "", runLine, "must write to stderr or /dev/null"},
		"output to a file":          {">&2", ">/tmp/example-log", runLine, "only be redirected"},
		"output appended":           {">&2", ">>/dev/null", runLine, "only be redirected"},
		"errors redirected":         {">&2", ">&2 2>/tmp/example-log", runLine, "only be redirected"},
		"second check":              {"fi\n", "fi\nif [ -x \"$check\" ]; then\n" + run + "\nfi\n", 7, form},
		"check in the background":   {run, `  "$check" ask codex </dev/null >&2 &`, runLine, form},
		"two programs":              {run, run + "\n" + run, 4, form},
		"other branch":              {"fi\n", "else\n  exit 1\nfi\n", 4, form},
		"exec in the check":         {run, `  exec "$check" "$@"`, runLine, form},
		"exit code differs":         {"exit 77", "exit 78", runLine, "one fixed exit code"},
		"exit code from a variable": {"exit 77", `exit "$?"`, runLine, "one fixed exit code"},
		"zero stops the start":      {`!= 77 ] || exit 77`, `!= 0 ] || exit 0`, runLine, "one fixed exit code"},
		"success only":              {` || [ "$?" != 77 ] || exit 77`, ` || exit 77`, runLine, form},
		"assignment before it":      {`  "$check" ask`, `  EXAMPLE=1 "$check" ask`, runLine, form},
		"second assignment":         {"check=", "other=/tmp/other\ncheck=", 4, form},
		"two in one line":           {"check=", "other=1 check=", 3, form},
		"protected name":            {"check=", "CODEX_HOME=/tmp/other\ncheck=", 3, "new lower-case name"},
		"protected lower-case name": {"check=", "https_proxy=/tmp/other\ncheck=", 3, "new lower-case name"},
		"path changed":              {"check=", "PATH=/tmp/other\ncheck=", 3, "new lower-case name"},
		"export":                    {"check=", "export check=", 3, form},
		"assignment after it":       {"fi\n", "fi\nother=1\n", 7, form},
		"assignment inside it":      {run, "  other=1\n" + run, 4, form},
		"source":                    {"if [", ". \"$HOME/.profile\"\nif [", 4, form},
		"source by name":            {run, `  source "$check"`, runLine, form},
		"eval":                      {run, `  eval "$check"`, runLine, form},
		"function":                  {"if [", "exec() { :; }\nif [", 4, form},
		"directory change":          {"if [", "cd /tmp\nif [", 4, form},
		"shell option":              {"if [", "set -a\nif [", 4, form},
		"another program is run":    {`  "$check" ask`, `  "$HOME/.local/bin/other" ask`, runLine, form},
		"program found by PATH":     {`check="$HOME/.local/bin/example-check"`, `check=example-check`, 3, "must be a fixed full path"},
		"program from a command":    {`check="$HOME/.local/bin/example-check"`, `check="$(command -v example-check)"`, 3, "must be a fixed full path"},
		"program from a variable":   {`check="$HOME/.local/bin/example-check"`, `check="$OTHER/example-check"`, 3, "must be a fixed full path"},
		"program unquoted":          {`check="$HOME/.local/bin/example-check"`, `check=$HOME/.local/bin/example-check`, 3, "must be a fixed full path"},
		"program with a line break": {"bin/example-check", "bin/example\ncheck", 3, "must be a fixed full path"},
		"unnamed line break":        {precheckEntry[strings.Index(precheckEntry, "check="):strings.Index(precheckEntry, "fi\n")], strings.ReplaceAll("if [ -x P ]; then\n  P </dev/null >&2 || [ \"$?\" != 77 ] || exit 77\n", "P", "\"$HOME/.local/bin/example\ncheck\""), 3, "must be a fixed full path"},
		"program goes up":           {".local/bin/example-check", ".local/bin/../bin/example-check", 3, "may not contain .."},
		"interpreter":               {`check="$HOME/.local/bin/example-check"`, `check=/bin/sh`, 3, "interpreter or command runner"},
		"nothing after the check":   {"exec \"$HOME/.local/share/fnm/aliases/default/bin/codex\" \"$@\"\n", "", 3, form},
		"arguments changed":         {`codex" "$@"`, `codex" -c model_provider=other "$@"`, 7, "may only be followed by"},
	} {
		t.Run(name, func(t *testing.T) {
			src := strings.Replace(precheckEntry, tc.old, tc.new, 1)
			if src == precheckEntry {
				t.Fatal("missing pattern")
			}
			checkRejection(t, check(t, src), entry, tc.line, tc.rule)
		})
	}
	t.Run("name already in the environment", func(t *testing.T) {
		writePrivateExec(t, entry, precheckEntry, 0o755)
		checkRejection(t, checkCodexMachineRoute(entry, home, cwd, append(env, "check=1")), entry, 3, "new lower-case name")
	})
	t.Run("only in the first script", func(t *testing.T) {
		inner := writePrivateExec(t, filepath.Join(real, ".local", "entry", "inner"), precheckEntry, 0o755)
		checkRejection(t, check(t, "#!/bin/sh\nexec \""+inner+"\" \"$@\"\n"), inner, 3, "only the script Persona starts first")
	})
	t.Run("program others can write", func(t *testing.T) {
		if err := os.Chmod(program, 0o777); err != nil {
			t.Fatal(err)
		}
		checkRejection(t, check(t, precheckEntry), entry, 3, "other users cannot write")
		if err := os.Chmod(program, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(program), 0o777); err != nil {
			t.Fatal(err)
		}
		checkRejection(t, check(t, precheckEntry), entry, 3, "other users can write a directory above it")
		if err := os.Chmod(filepath.Dir(program), 0o700); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("program in the project", func(t *testing.T) {
		writePrivateExec(t, filepath.Join(cwd, "example-check"), "#!/bin/sh\n", 0o755)
		checkRejection(t, check(t, strings.Replace(precheckEntry, "$HOME/.local/bin", "$HOME/work", 1)), entry, 3, "through the working project")
	})

	// The real shell: the check cannot touch what Codex gets, and one exit code alone stops the start.
	t.Run("real run", func(t *testing.T) {
		writePrivateExec(t, filepath.Join(real, ".local/share/fnm/aliases/default/lib/node_modules/@openai/codex/bin/codex.js"),
			"#!/bin/sh\nprintf '[%s]' \"$@\"\nprintf ' name=%s in=' \"${check-unset}\"\ncat\n", 0o755)
		for _, src := range []string{precheckEntry, strings.Replace(precheckEntry, "exec \"$HOME/.local/share", "exec \"$HOME/.local/bin/sandbox-runner\" codex \"$HOME/.local/share", 1)} {
			if strings.Contains(src, "sandbox-runner") && !bwrapRunnableOnHost() {
				continue
			}
			for code, want := range map[int]string{0: "[a b][] name=unset in=typed", 1: "[a b][] name=unset in=typed", 78: "[a b][] name=unset in=typed", 77: ""} {
				writePrivateExec(t, program, fmt.Sprintf("#!/bin/sh\necho noise\ncat\nCODEX_HOME=/other\nexport CODEX_HOME\nexit %d\n", code), 0o755)
				if err := check(t, src); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(entry, "a b", "")
				cmd.Dir, cmd.Env, cmd.Stdin = cwd, env, strings.NewReader("typed")
				out, err := cmd.Output()
				if string(out) != want || (cmd.ProcessState.ExitCode() == 77) != (code == 77) {
					t.Fatalf("check exits %d: Codex got %q, err %v, want %q", code, out, err, want)
				}
			}
		}
	})
	if err := checkCodexMachineRoute(sandboxed, home, cwd, env); err != nil {
		t.Fatalf("the plain entry must still pass: %v", err)
	}
}

func TestCodexMachineRouteRejectionPlace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX launcher scripts are not used on Windows")
	}
	home, real, _, wrapper, _, cwd := setupSymlinkHomeCodexSandboxFixture(t)
	target := filepath.Join(filepath.Dir(wrapper), "codex-wrapper")
	runner := filepath.Join(real, ".local", "bin", "sandbox-runner")
	bin := writePrivateExec(t, filepath.Join(real, ".local", "bin", "bwrap"), testELFHeader, 0o755)
	env := []string{"HOME=" + home, "PATH=" + filepath.Dir(bin)}
	plain, err := os.ReadFile(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(runner)
	if err != nil {
		t.Fatal(err)
	}
	// Whatever a script writes holds this mark, and no refusal may.
	const mark = "example-mark"
	local := filepath.Join(real, ".local", mark)
	for path, mode := range map[string]os.FileMode{"writable": 0o777, "plain": 0o600, "large": 0o755, "open/codex": 0o755, "closed/codex": 0o755} {
		writePrivateExec(t, filepath.Join(local, path), "#!/bin/sh\n"+strings.Repeat("# "+path+"\n", 1000), mode)
	}
	for path, mode := range map[string]os.FileMode{"open": 0o777, "closed": 0} {
		if err := os.Chmod(filepath.Join(local, path), mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(local, "closed"), 0o700) })
	for link, to := range map[string]string{filepath.Join(local, "dangling"): mark, filepath.Join(cwd, mark): bin} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	inner := writePrivateExec(t, filepath.Join(filepath.Dir(target), "inner"), "#!/bin/sh\n\nexec \""+target+"\" \"$@\"\n", 0o700)
	start := func(words string) string { return "#!/bin/sh\n\nexec " + words + " \"$@\"\n" }
	file := func(path string) string { return `"$HOME/.local/` + mark + "/" + path + `"` }
	box := `"$HOME/.local/bin/sandbox-runner"`
	codex := `"` + routeFixtureCodex(home) + `"`
	const missing, noTarget, noCheck = "the program after exec: the file does not exist", `the Codex program before "$@": the file does not exist`, "the program of the check: the file does not exist"
	for name, tc := range map[string]struct {
		entry, launcher string // "" keeps the fixture's
		file            string
		line            int
		rule            string
	}{
		"command before exec":          {"#!/bin/sh\n\n# note\nexport TOKEN=" + mark + "\nexec \"" + routeFixtureCodex(home) + "\" \"$@\"\n", "", target, 4, "before exec only one check"},
		"added argument":               {"#!/bin/sh\nexec \"" + routeFixtureCodex(home) + "\" \"$@\" " + mark + "\n", "", target, 2, `a final "$@"`},
		"not a script":                 {"exec codex\n", "", target, 1, "first line must be"},
		"broken shell":                 {"#!/bin/sh\nexec \"unfinished\n", "", target, 2, "not valid"},
		"missing program":              {start(file("none")), "", target, 3, missing},
		"dangling link":                {start(file("dangling")), "", target, 3, missing},
		"program others can write":     {start(file("writable")), "", target, 3, "regular executable file that other users cannot write"},
		"program not executable":       {start(file("plain")), "", target, 3, "regular executable file"},
		"program is a directory":       {start(file("closed")), "", target, 3, "regular executable file"},
		"program below a file":         {start(file("large/codex")), "", target, 3, "not a directory"},
		"program too large":            {start(file("large")), "", target, 3, "not too large"},
		"directory others can write":   {start(file("open/codex")), "", target, 3, "other users can write a directory above it"},
		"program in the project":       {start(`"$HOME/work/` + mark + `"`), "", target, 3, "through the working project"},
		"path goes up":                 {start(file("../bin/bwrap")), "", target, 3, "may not contain .."},
		"path not full":                {start(mark), "", target, 3, "by its full path"},
		"unknown variable":             {start(`"$HOME/` + mark + `/$OTHER"`), "", target, 3, "fixed words"},
		"scripts in a loop":            {start(`"` + inner + `"`), "", inner, 3, "in a loop"},
		"script starts itself":         {start(`"` + target + `"`), "", target, 3, "in a loop"},
		"bwrap option":                 {start(bin + " --bind /" + mark + " /etc -- " + codex), "", target, 3, "isolation flags"},
		"program on a later line":      {start(bin + " --unshare-all \\\n  -- " + file("none")), "", target, 4, noTarget},
		"word on a later line":         {start(bin + " --unshare-all \\\n  \\\n  $" + mark), "", target, 5, "fixed words"},
		"bwrap program missing":        {start(bin + " -- " + file("none")), "", target, 3, noTarget},
		"sandbox launcher missing":     {start(file("none") + " codex " + codex), "", target, 3, missing},
		"sandboxed program missing":    {start(box + " codex " + file("none")), "", target, 3, noTarget},
		"sandbox launcher arguments":   {start(box + " " + mark + " " + codex), "", target, 3, "may only be followed by"},
		"checked program missing":      {strings.Replace(precheckEntry, "bin/example-check", mark+"/none", 1), "", target, 3, noCheck},
		"unnamed program missing":      {strings.ReplaceAll(strings.Replace(precheckEntry, "check=\"$HOME/.local/bin/example-check\"\n", "", 1), `"$check"`, file("none")), "", target, 3, noCheck},
		"interpreter":                  {"#!/" + mark + "/sh\nexec " + codex + " \"$@\"\n", "", target, 1, "first line must be"},
		"shell launcher command":       {"", "#!/bin/sh\n# note\nshift\n/usr/bin/env TOKEN=" + mark + " \"$@\"\n", runner, 4, "harmless commands"},
		"shell launcher provider":      {"", "#!/bin/sh\nshift\nCODEX_HOME=/tmp/" + mark + "\nexec " + bin + " -- \"$@\"\n", runner, 3, "may not set CODEX_HOME"},
		"shell launcher over lines":    {"", "#!/bin/sh\n# note\nshift\nexec " + bin + " --setenv \\\n  CODEX_HOME /" + mark + " -- \"$@\"\n", runner, 4, "may not set CODEX_HOME"},
		"shell launcher directory":     {"", "#!/bin/sh\nshift\nPWD=/" + mark + "\nexec " + bin + " -- \"$@\"\n", runner, 3, "PWD"},
		"shell launcher mount":         {"", "#!/bin/sh\nshift\n\nexec " + bin + " --bind /tmp/" + mark + " /etc -- \"$@\"\n", runner, 4, "could hide or replace Codex"},
		"shell launcher no box":        {"", "#!/bin/sh\nshift\necho ok\n", runner, 0, "no command that always runs starts the sandbox"},
		"python provider":              {"", "#!/usr/bin/python3 -I\nimport os, sys\n\nos.environ['OPENAI_BASE_URL'] = '" + mark + "'\nos.execv('" + bin + "', ['bwrap', '--', *sys.argv[2:]])\n", runner, 4, "may not set CODEX_HOME"},
		"python provider after a note": {"", "#!/usr/bin/python3 -I\n\"\"\"Never touches model_provider\nor CODEX_HOME=.\"\"\"\nimport os, sys\nos.environ['CODEX_HOME'] = '" + mark + "'\nos.execv('" + bin + "', ['bwrap', '--', *sys.argv[2:]])\n", runner, 5, "may not set CODEX_HOME"},
		"python provider after a text": {"", "#!/usr/bin/python3 -I\nimport os, sys\ntext = \"\"\"one\ntwo\nthree\"\"\"\nos.environ['CODEX_HOME'] = '" + mark + "'\nos.execv('" + bin + "', ['bwrap', '--', *sys.argv[2:]])\n", runner, 6, "may not set CODEX_HOME"},
		"python option":                {"", "#!/usr/bin/python3 -I\n\"\"\"Two\nlines.\"\"\"\nimport os, sys\nextra = (\n    1,\n)\nflag = '--profile=" + mark + "'\nos.execv('" + bin + "', ['bwrap', '--', *sys.argv[2:]])\n", runner, 8, "may not add or build options"},
		"python built text":            {"", "#!/usr/bin/python3 -I\nimport os, sys\ndash = chr(45)\nos.execv('" + bin + "', ['bwrap', '--', *sys.argv[2:]])\n", runner, 3, "built at run time"},
		"python built text, later":     {"", "#!/usr/bin/python3 -I\nimport os, sys\ndash = '" + mark + "'.join(\n    [\n        chr(45),\n    ])\nos.execv('" + bin + "', ['bwrap', '--', *sys.argv[2:]])\n", runner, 5, "built at run time"},
		"python other program":         {"", "#!/usr/bin/python3 -I\nimport os, sys\nif sys.argv[1] == 'codex':\n    os.execv('/bin/sh', ['sh', '" + mark + "'])\n", runner, 4, "only a trusted bwrap"},
		"python mount":                 {"", "#!/usr/bin/python3 -I\nimport os, sys\nargs = ['bwrap',\n        '--bind', '/tmp/" + mark + "', '/etc']\nos.execv('" + bin + "', args + ['--'] + sys.argv[2:])\n", runner, 3, "could hide or replace Codex"},
		"unknown interpreter":          {"", "#!/" + mark + "/python3\n1\n", runner, 1, "trusted sh, dash, bash or python3"},
		"shell launcher broken":        {"", "#!/bin/sh\nshift\necho \"" + mark + "\n", runner, 3, "not valid shell"},
		"python launcher broken":       {"", "#!/usr/bin/python3 -I\nimport os\nx = '" + mark + "\n", runner, 3, "not Python this check can read"},
		"python bracket left open":     {"", "#!/usr/bin/python3 -I\nimport os\nx = [\n    '" + mark + "', (\n", runner, 3, "not Python this check can read"},
		"python bracket too many":      {"", "#!/usr/bin/python3 -I\nx = ['" + mark + "',\n     ])\n", runner, 3, "not Python this check can read"},
		"python empty":                 {"", "#!/usr/bin/python3 -I\n# " + mark + "\n", runner, 0, "starts the sandbox"},
		"python direct start":          {"", "#!/usr/bin/python3 -I\nimport os, sys\ncmd = sys.argv[2:]\nif cmd != ['" + mark + "']:\n    os.execv(cmd[0], cmd)\n", runner, 5, "skip the sandbox only once"},
	} {
		t.Run(name, func(t *testing.T) {
			entry := tc.entry
			if entry == "" {
				entry = string(plain)
			}
			writePrivateExec(t, target, entry, 0o700)
			launcher := tc.launcher
			if launcher == "" {
				launcher = string(fixture)
			}
			writePrivateExec(t, runner, launcher, 0o700)
			err := checkCodexMachineRoute(wrapper, home, cwd, env)
			checkRejection(t, err, tc.file, tc.line, tc.rule)
			if !strings.HasPrefix(err.Error(), "a machine-routed Codex launcher needs the native CLI or its official launcher: ") || strings.Contains(err.Error(), mark) {
				t.Fatalf("message %q loses its beginning or quotes the script", err)
			}
		})
	}
	t.Run("writable script", func(t *testing.T) {
		writePrivateExec(t, target, string(plain), 0o777)
		checkRejection(t, checkCodexMachineRoute(wrapper, home, cwd, env), wrapper, 0, "other users cannot write")
	})
	t.Run("program in a closed directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every directory")
		}
		writePrivateExec(t, target, start(file("closed/codex")), 0o700)
		err := checkCodexMachineRoute(wrapper, home, cwd, env)
		checkRejection(t, err, target, 3, "cannot be read")
		if strings.Contains(err.Error(), mark) {
			t.Fatalf("message %q quotes the script", err)
		}
	})
	t.Run("script in the project", func(t *testing.T) {
		inside := writePrivateExec(t, filepath.Join(cwd, "bin", "codex"), string(plain), 0o755)
		checkRejection(t, checkCodexMachineRoute(inside, home, cwd, env), inside, 0, "through the working project")
	})
}
