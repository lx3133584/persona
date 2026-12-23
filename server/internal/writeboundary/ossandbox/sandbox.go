// Package ossandbox restricts a spawned assistant process and its children to
// the engine's required runtime directories and the configured writable roots.
//
//persona:layer application
package ossandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/osproc"
)

const Command = "assistant-write-sandbox"

// Prefix returns the argv used before a native engine's executable.
func Prefix(bin string, roots []string) ([]string, error) {
	if len(roots) == 0 {
		return nil, errors.New("assistant write sandbox requires writable directories")
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) || root == filepath.VolumeName(root)+string(filepath.Separator) || strings.ContainsAny(root, "\x00\r\n") {
			return nil, errors.New("invalid assistant write sandbox root")
		}
	}
	switch runtime.GOOS {
	case "darwin":
		var profile strings.Builder
		profile.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n(allow file-write-data (literal \"/dev/null\" \"/dev/tty\"))\n")
		for _, root := range roots {
			profile.WriteString("(allow file-write* (subpath " + strconv.Quote(root) + "))\n")
		}
		return []string{"/usr/bin/sandbox-exec", "-p", profile.String()}, nil
	case "linux":
		if !filepath.IsAbs(bin) {
			return nil, errors.New("assistant write sandbox requires an absolute node binary")
		}
		raw, err := json.Marshal(roots)
		if err != nil {
			return nil, err
		}
		return []string{bin, Command, string(raw), "--"}, nil
	default:
		return nil, fmt.Errorf("assistant write sandbox is unavailable on %s", runtime.GOOS)
	}
}

// terminalFlag makes Command allow terminals too, in a /dev/pts of the process's own.
const terminalFlag = "--terminal"

// TerminalPrefix is Prefix for an engine that opens a terminal for every command it runs (agy). On Linux the process may
// open terminals when the wrapper in front of it gave it a /dev/pts of its own, where it sees no other terminal of this
// user. Everywhere else it starts as behind Prefix, where no terminal opens, and says why on stderr.
func TerminalPrefix(bin string, roots []string) ([]string, error) {
	prefix, err := Prefix(bin, roots)
	if err != nil || runtime.GOOS != "linux" {
		return prefix, err
	}
	return slices.Insert(prefix, 2, terminalFlag, strconv.FormatUint(sharedTerminals(), 10)), nil
}

// outsideFlag makes Command run a computer's own wrapper in front of the write sandbox instead of the sandbox itself.
const outsideFlag = "--outside"

type outsideStep struct {
	Home    string   `json:"home"`
	Path    string   `json:"path"`
	Wrapper []string `json:"wrapper"`
}

// OutsidePrefix returns the argv that runs wrapper under home and path, whatever HOME and PATH the process it is put
// in front of was given, and gives that process its own two back once the wrapper is in place. A wrapper finds what
// to hide from HOME and its tools from PATH, while an account profile's agy runs under a HOME of its own.
func OutsidePrefix(bin, home, path string, wrapper []string) ([]string, error) {
	if !filepath.IsAbs(bin) || !filepath.IsAbs(home) || len(wrapper) == 0 {
		return nil, errors.New("an outer wrapper requires an absolute node binary, a home directory and a command")
	}
	raw, err := json.Marshal(outsideStep{Home: home, Path: path, Wrapper: wrapper})
	if err != nil {
		return nil, err
	}
	return []string{bin, Command, outsideFlag, string(raw), "--"}, nil
}

// outsideCommand is what OutsidePrefix's process becomes: the wrapper's argv around rest, and the environment both
// start with. Only HOME and PATH, which are paths, are named in the argv; every other value stays in the environment.
func outsideCommand(raw string, rest, environ []string) (argv, env []string, err error) {
	var step outsideStep
	if err := json.Unmarshal([]byte(raw), &step); err != nil || len(step.Wrapper) == 0 || !filepath.IsAbs(step.Home) {
		return nil, nil, errors.New("invalid outer wrapper step")
	}
	argv = append(slices.Clone(step.Wrapper), "/usr/bin/env")
	var assign []string
	for _, name := range []string{"HOME", "PATH"} {
		value, set := "", false
		for _, kv := range environ {
			if v, ok := strings.CutPrefix(kv, name+"="); ok {
				value, set = v, true
			}
		}
		if set {
			assign = append(assign, name+"="+value)
		} else {
			argv = append(argv, "-u", name)
		}
	}
	env = slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		return strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "PATH=")
	})
	return slices.Concat(argv, assign, rest), append(env, "HOME="+step.Home, "PATH="+step.Path), nil
}

func Run(args []string) error {
	if len(args) >= 4 && args[0] == outsideFlag && args[2] == "--" {
		argv, env, err := outsideCommand(args[1], args[3:], os.Environ())
		if err != nil {
			return err
		}
		return osproc.Exec(argv[0], argv, env)
	}
	var terminals *os.File
	if len(args) > 2 && args[0] == terminalFlag {
		shared, err := strconv.ParseUint(args[1], 10, 64)
		if err != nil {
			return errors.New("invalid assistant write sandbox terminal step")
		}
		if terminals, err = ownTerminals(shared); err != nil {
			fmt.Fprintln(os.Stderr, "persona: commands cannot open a terminal here:", err)
		}
		args = args[2:]
	}
	if len(args) < 3 || args[1] != "--" {
		return errors.New("assistant write sandbox requires roots and an executable")
	}
	var roots []string
	if err := json.Unmarshal([]byte(args[0]), &roots); err != nil || len(roots) == 0 {
		return errors.New("invalid assistant write sandbox directories")
	}
	return replaceWithRestrictedProcess(roots, terminals, args[2:])
}
